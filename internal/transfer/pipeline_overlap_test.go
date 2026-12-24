package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func awaitStage(t *testing.T, ch <-chan struct{}, stage string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", stage)
	}
}

func onceRelease(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func cleanupPipeline(t *testing.T, c *StreamCopyer, releases ...func()) {
	t.Helper()

	// Release fault-injection gates and join workers before model or global-hook cleanup.
	t.Cleanup(func() {
		for _, release := range releases {
			release()
		}
		if err := c.Wait(); err != nil {
			t.Errorf("pipeline teardown failed: %v", err)
		}
	})
}

func TestPipelineOverlapsHashWriteAndLinearClose(t *testing.T) {
	// Model hooks see resolved output paths; results retain the caller's original names.
	root := t.TempDir()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("parallel content"), 64<<10)
	source := writeSourceFile(t, root, "source", content)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	resolvedA, resolvedB := filepath.Join(resolved, "a"), filepath.Join(resolved, "b")

	// Hold hashing and the first Close independently while both ordered data writes progress.
	hashStarted, _, releaseHash := holdContentHash(t)
	closeStarted, secondWrite, closeGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseClose := onceRelease(closeGate)
	var closeOnce, writeOnce sync.Once
	model := newLTFSModel(ltfsModelConfig{capture: true, entered: func(op, path string) {
		if op == "close" && path == resolvedA {
			closeOnce.Do(func() { close(closeStarted) })
			<-closeGate
		}
		if op == "write" && path == resolvedB {
			writeOnce.Do(func() { close(secondWrite) })
		}
	}})
	t.Cleanup(model.shutdown)

	// Keep fixture cleanup behind every accepted transfer, including an early test failure.
	results := make(chan Result, 2)
	c, err := NewStream(context.Background(), func(batch []Result) error {
		for _, r := range batch {
			results <- r
		}
		return nil
	}, WithHashPolicy(HashRead), WithResultBatch(1), SetToDevice(LinearDevice(true)))
	if err != nil {
		t.Fatal(err)
	}
	cleanupPipeline(t, c, releaseClose, releaseHash)
	c.filesystem = ltfsFilesystem{transferFilesystem: c.fs(), model: model}
	if err := c.Submit(&SimpleJob{Path: source, Dsts: []string{a}}, &SimpleJob{Path: source, Dsts: []string{b}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()

	// A's Close and B's Write both start while A's digest remains unavailable.
	awaitStage(t, hashStarted, "hash consumer")
	awaitStage(t, closeStarted, "first Close before hash completion")
	awaitStage(t, secondWrite, "second Write before first Close completion")
	select {
	case r := <-results:
		t.Fatalf("premature result: %+v", r)
	default:
	}
	releaseClose()
	releaseHash()
	awaitStage(t, done, "pipeline drain")
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := model.validate(); err != nil {
		t.Fatal(err)
	}

	// The same bytes reach both destinations once, while linear application Write never overlaps.
	want := sha256.Sum256(content)
	for range 2 {
		r := <-results
		if r.Err != nil || r.Targets[0].Err != nil || !bytes.Equal(r.SHA256, want[:]) {
			t.Fatalf("result: %+v", r)
		}
	}
	for _, path := range []string{resolvedA, resolvedB} {
		out := model.outputs[path]
		if out == nil || !out.committed || !bytes.Equal(out.data, content) {
			t.Fatalf("output %q is incomplete", path)
		}
	}
	if model.peakWrite != 1 || model.accepted != int64(2*len(content)) {
		t.Fatalf("write concurrency=%d accepted=%d", model.peakWrite, model.accepted)
	}
}

func TestMockSingleFUSEDispatchQueuesWriteBehindClose(t *testing.T) {
	// A waiting Close holds the calibrated single FUSE dispatcher, independently of application calls.
	synctest.Test(t, func(t *testing.T) {
		closeGate, closeEntered, writeCalled, writeEntered := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		m := newLTFSModel(ltfsModelConfig{dispatchers: 1, before: func(op, path string) {
			if op == "write" {
				close(writeCalled)
			}
		}, entered: func(op, path string) {
			if op == "close" {
				close(closeEntered)
				<-closeGate
			}
			if op == "write" {
				close(writeEntered)
			}
		}})
		a, b := &ltfsOutput{model: m, path: "a"}, &ltfsOutput{model: m, path: "b"}
		go func() { _ = a.Close() }()
		<-closeEntered
		go func() { _, _ = b.Write([]byte("x")) }()
		<-writeCalled
		synctest.Wait()
		select {
		case <-writeEntered:
			t.Fatal("Write executed inside a blocked single-dispatch Close")
		default:
		}
		close(closeGate)
		<-writeEntered
		synctest.Wait()
		if err := m.validate(); err != nil {
			t.Fatal(err)
		}
		m.shutdown()
	})
}

func TestPipelineLinearReadAdvancesBeforeSourceClose(t *testing.T) {
	// Tape source reads retain their order, while the prior descriptor closes independently.
	root := t.TempDir()
	a := writeSourceFile(t, root, "a", []byte("aaaa"))
	b := writeSourceFile(t, root, "b", []byte("bbbb"))
	gate, closing, reading := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := onceRelease(gate)
	var closeOnce, readOnce sync.Once
	m := newLTFSModel(ltfsModelConfig{entered: func(op, path string) {
		if op == "source-close" && path == a {
			closeOnce.Do(func() { close(closing) })
			<-gate
		}
		if op == "read" && path == b {
			readOnce.Do(func() { close(reading) })
		}
	}})
	t.Cleanup(m.shutdown)

	// Join source closure before shutting down the model, even when an observation fails.
	var seen atomic.Int64
	c, err := NewStream(context.Background(), func(r []Result) error { seen.Add(int64(len(r))); return nil }, WithHashPolicy(HashRead), SetFromDevice(LinearDevice(true)))
	if err != nil {
		t.Fatal(err)
	}
	cleanupPipeline(t, c, release)
	c.filesystem = ltfsFilesystem{transferFilesystem: c.fs(), model: m, readPositions: map[string]int64{a: 0, b: 4}}
	if err := c.Submit(&SimpleJob{Path: a}, &SimpleJob{Path: b}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()

	// The next source can read while the preceding source still owns its Close.
	awaitStage(t, closing, "first source Close")
	awaitStage(t, reading, "second ordered Read")
	release()
	awaitStage(t, done, "source drain")
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	if seen.Load() != 2 || m.peakRead != 1 || m.seeks != 0 {
		t.Fatalf("results=%d read concurrency=%d seeks=%d", seen.Load(), m.peakRead, m.seeks)
	}
}

func TestPipelineLateCloseNoSpaceKeepsAlreadyStartedOutcome(t *testing.T) {
	// Model hooks see resolved output paths; results retain the caller's original names.
	root := t.TempDir()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	src := writeSourceFile(t, root, "source", []byte("late close"))
	a, b, d := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "d")
	resolvedA, resolvedB, resolvedD := filepath.Join(resolved, "a"), filepath.Join(resolved, "b"), filepath.Join(resolved, "d")

	// The first late Close fails only after the second Write has entered; the third must stay unstarted.
	secondStarted, secondGate := make(chan struct{}), make(chan struct{})
	releaseSecond := onceRelease(secondGate)
	m := newLTFSModel(ltfsModelConfig{before: func(op, path string) {
		if op == "write" && path == resolvedB {
			close(secondStarted)
			<-secondGate
		}
	}, closeError: func(path string) error {
		if path == resolvedA {
			// Teardown also releases this wait if the second writer never reaches the hook.
			select {
			case <-secondStarted:
			case <-secondGate:
			}
			return syscall.ENOSPC
		}
		return nil
	}})
	t.Cleanup(m.shutdown)

	// Retain all outcomes while cleanup can release a blocked writer after an assertion fails.
	results := make(chan Result, 3)
	c, err := NewStream(context.Background(), func(batch []Result) error {
		for _, r := range batch {
			results <- r
		}
		return nil
	}, WithHashPolicy(HashRead), WithResultBatch(1), SetToDevice(LinearDevice(true)))
	if err != nil {
		t.Fatal(err)
	}
	cleanupPipeline(t, c, releaseSecond)
	c.filesystem = ltfsFilesystem{transferFilesystem: c.fs(), model: m}
	if err := c.Submit(&SimpleJob{Path: src, Dsts: []string{a}}, &SimpleJob{Path: src, Dsts: []string{b}}, &SimpleJob{Path: src, Dsts: []string{d}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()

	// Observe the authoritative failure before allowing the already-started writer to finish.
	awaitStage(t, secondStarted, "second Write before first Close failure")
	var first Result
	select {
	case first = <-results:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the late Close failure")
	}
	if len(first.Targets) != 1 || first.Targets[0].Path != a || !errors.Is(first.Targets[0].Err, syscall.ENOSPC) || !errors.Is(first.Targets[0].Err, ErrTargetNoSpace) {
		t.Fatalf("first result: %+v", first)
	}
	releaseSecond()
	awaitStage(t, done, "late-error drain")
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}

	// Already admitted work reports its real success; later work never allocates an output.
	outcomes := map[string]Result{a: first}
	for range 2 {
		r := <-results
		outcomes[r.Job.(*SimpleJob).Dsts[0]] = r
	}
	if outcomes[b].Err != nil || outcomes[b].Targets[0].Err != nil || !errors.Is(outcomes[d].Err, ErrTargetNoSpace) {
		t.Fatalf("outcomes: %+v", outcomes)
	}
	firstOutput, secondOutput := m.outputs[resolvedA], m.outputs[resolvedB]
	if m.outputs[resolvedD] != nil || firstOutput == nil || secondOutput == nil ||
		!firstOutput.discarded || firstOutput.committed || !secondOutput.committed {
		t.Fatal("late Close publication/admission mismatch")
	}
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineRandomTargetsWriteConcurrently(t *testing.T) {
	// Two target consumers must reach Write together even with only one active file.
	root := t.TempDir()
	src := writeSourceFile(t, root, "source", []byte("fanout"))
	gate := make(chan struct{})
	release := onceRelease(gate)
	entered := make(chan struct{}, 2)
	m := newLTFSModel(ltfsModelConfig{capture: true, before: func(op, path string) {
		if op == "write" {
			entered <- struct{}{}
			<-gate
		}
	}})
	t.Cleanup(m.shutdown)

	// Release both consumers and join the run before model cleanup on every test exit.
	c, err := NewStream(context.Background(), func([]Result) error { return nil }, WithHashPolicy(HashRead), SetToDevice(DeviceThreads(1)))
	if err != nil {
		t.Fatal(err)
	}
	cleanupPipeline(t, c, release)
	c.filesystem = ltfsFilesystem{transferFilesystem: c.fs(), model: m}
	if err := c.Submit(&SimpleJob{Path: src, Dsts: []string{filepath.Join(root, "a"), filepath.Join(root, "b")}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()

	// Both target writers must enter before either may finish its first Write.
	awaitStage(t, entered, "first random target Write")
	awaitStage(t, entered, "second random target Write")
	release()
	awaitStage(t, done, "fanout drain")
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	if m.peakWrite != 2 {
		t.Fatalf("target concurrency=%d", m.peakWrite)
	}
}

func TestPipelineResultBatchLargerThanLifetimeLimit(t *testing.T) {
	// The lightweight result buffer must not retain file slots until the caller's large batch fills.
	root := t.TempDir()
	source := writeSourceFile(t, root, "source", nil)
	const total = transferLimit * 3
	seen := 0
	c, err := NewStream(context.Background(), func(results []Result) error { seen += len(results); return nil }, WithResultBatch(total), WithResultBuffer(1), WithResultFlushInterval(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for range total {
		if err := c.Submit(&SimpleJob{Path: source}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Wait(); err != nil {
		t.Fatal(err)
	}
	if seen != total {
		t.Fatalf("results=%d want=%d", seen, total)
	}
}
