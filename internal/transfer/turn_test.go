package transfer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/fileio/signature"
)

// turnFilesystem opens sources through hook, which observes every read of a path.
type turnFilesystem struct {
	transferFilesystem
	read func(path string, read func() (int, error)) (int, error)
}

func (f turnFilesystem) Open(path string, mode ReadMode, info os.FileInfo) (fileio.Input, error) {
	input, err := f.transferFilesystem.Open(path, mode, info)
	if err != nil {
		return input, err
	}
	input.Reader = &turnReader{ReadCloser: input.Reader, path: path, hook: f.read}
	return input, nil
}

type turnReader struct {
	io.ReadCloser
	path string
	hook func(path string, read func() (int, error)) (int, error)
}

func (r *turnReader) Read(p []byte) (int, error) {
	return r.hook(r.path, func() (int, error) { return r.ReadCloser.Read(p) })
}

// hashFiles hashes paths through an engine with opts and returns the engine's error.
func hashFiles(t *testing.T, paths []string, read func(string, func() (int, error)) (int, error), opts ...Option) {
	t.Helper()
	var hashed atomic.Int64
	opts = append(opts, WithHashPolicy(HashRead), func(o *option) *option {
		o.wrapFilesystem = func(native transferFilesystem) transferFilesystem { return turnFilesystem{native, read} }
		return o
	})
	engine, err := NewStream(context.Background(), func(results []Result) error {
		for _, result := range results {
			if result.Err != nil || len(result.SHA256) != 32 {
				t.Errorf("incomplete result: %+v", result)
			}
			hashed.Add(1)
		}
		return nil
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]Item, 0, len(paths))
	for _, path := range paths {
		items = append(items, &SimpleJob{Path: path})
	}
	if err := engine.Submit(items...); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	if hashed.Load() != int64(len(paths)) {
		t.Fatalf("hashed %d of %d files", hashed.Load(), len(paths))
	}
}

// writeFiles creates count files of size bytes.
func writeFiles(t *testing.T, count, size int) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, count)
	for i := range count {
		path := filepath.Join(dir, fmt.Sprintf("file-%03d", i))
		if err := os.WriteFile(path, bytes.Repeat([]byte{byte(i)}, size), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return paths
}

func TestLargeSourcesReadInWholeTurns(t *testing.T) {
	// Each file of at least one turn is its own stream: reads on one disk never overlap, and a file reads
	// a whole turn before another file reads.
	const turn = 4 * batchSize
	const size = 3*turn + batchSize/2
	paths := writeFiles(t, 4, size)
	var mu sync.Mutex
	var active int
	var order []string
	done := make(map[string]int)
	read := func(path string, read func() (int, error)) (int, error) {
		// The read that finds the end of a file needs no turn.
		mu.Lock()
		if done[path] == size {
			mu.Unlock()
			return read()
		}
		active++
		if active > 1 {
			t.Error("two sources read one disk at once")
		}
		mu.Unlock()
		n, err := read()
		mu.Lock()
		defer mu.Unlock()
		active--
		done[path] += n
		for range (n + batchSize/2) / batchSize {
			order = append(order, path)
		}
		return n, err
	}
	// The buffer has room for every file, because a source that finds none gives the rest of its turn up.
	hashFiles(t, paths, read, WithBufferMemory(int64(len(paths))*(size+turn)), SetFromDevice(DeviceThreads(4)), SetToDevice(DeviceThreads(4)),
		WithDiskSchedule(DiskSchedule{Scheduler: oneGroupScheduler(), TurnBytes: turn}))

	// Every run of consecutive reads of one file is a whole turn or the end of the file.
	runs, seen := 0, make(map[string]int)
	for start := 0; start < len(order); {
		end := start
		for end < len(order) && order[end] == order[start] && end-start < turn/batchSize {
			end++
		}
		seen[order[start]] += end - start
		if end-start != turn/batchSize && seen[order[start]] < 3*turn/batchSize {
			t.Fatalf("turn %d reads %d MiB of %s, want %d", runs, end-start, filepath.Base(order[start]), turn/batchSize)
		}
		start, runs = end, runs+1
	}
	if runs < 12 {
		t.Fatalf("read in %d turns, want at least 12", runs)
	}
}

func TestSmallSourcesShareTurns(t *testing.T) {
	// Files smaller than a turn keep the run's read concurrency inside one turn, and the turn still ends
	// for another run's stream once its bytes are spent.
	synctest.Test(t, func(t *testing.T) {
		const turn = 4 * batchSize
		sched := oneGroupScheduler()
		paths := writeFiles(t, 64, batchSize/2)
		other := openStream(t, sched, "other", 1)
		defer other.Close()
		var active, most, sinceOther, longest atomic.Int64
		read := func(_ string, read func() (int, error)) (int, error) {
			n, err := read()
			if n == 0 {
				return n, err
			}
			now := active.Add(1)
			most.Store(max(most.Load(), now))
			longest.Store(max(longest.Load(), sinceOther.Add(int64(n))))
			time.Sleep(time.Millisecond)
			active.Add(-1)
			return n, err
		}
		done := make(chan struct{})
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			ctx, cancel := context.WithCancel(context.Background())
			go func() { <-done; cancel() }()
			for {
				if _, err := other.Turn(ctx); err != nil {
					return
				}
				if active.Load() != 0 {
					t.Error("another stream's turn overlaps the small files' reads")
				}
				sinceOther.Store(0)
				time.Sleep(time.Millisecond)
			}
		}()
		hashFiles(t, paths, read, WithBufferMemory(8*turn), SetFromDevice(DeviceThreads(8)), SetToDevice(DeviceThreads(8)),
			WithDiskSchedule(DiskSchedule{Scheduler: sched, TurnBytes: turn}))
		close(done)
		<-stopped
		if most.Load() < 4 {
			t.Errorf("at most %d small files read at once", most.Load())
		}
		if longest.Load() > turn {
			t.Errorf("small files read %d bytes in one turn of %d", longest.Load(), turn)
		}
	})
}

func TestSourceGivesUpTurnWhileBuffersAreFull(t *testing.T) {
	// A source whose consumer stalls holds no turn while its buffers are full.
	synctest.Test(t, func(t *testing.T) {
		const turn = 8 * batchSize
		sched := oneGroupScheduler()
		c := newTestStream(t, WithHashPolicy(HashOff), WithBufferMemory(2*turn), SetToDevice(LinearDevice(true)),
			WithDiskSchedule(DiskSchedule{Scheduler: sched, TurnBytes: turn}))
		gate := make(chan struct{})
		c.filesystem = pipelineFilesystem{create: func(*writeJob, targetSpec) (transferOutput, error) {
			return &pipelineOutput{write: func(p []byte) (int, error) { <-gate; return len(p), nil }}, nil
		}}
		const size = 6 * turn
		path := filepath.Join(t.TempDir(), "source")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		job := preparedFixture(c, 0, size, "target", &generatedReader{remaining: size})
		job.path, job.stat.info = path, info
		prepared := make(chan *writeJob, 1)
		prepared <- job
		close(prepared)
		out := c.copy(context.Background(), prepared)

		// The reader fills its memory and waits; another stream then gets a turn at once.
		synctest.Wait()
		other := openStream(t, sched, "other", 1)
		if holder(other.token) != nil {
			t.Error("a source with full buffers holds the disk")
		}
		if _, err := other.Turn(context.Background()); err != nil {
			t.Fatal(err)
		}
		other.Close()
		close(gate)
		for job := range out {
			if result := job.result(); result.Err != nil || result.Targets[0].Err != nil {
				t.Errorf("incomplete result: %+v", result)
			}
		}
	})
}

func TestDiskScheduleNeedsTwoTurnsOfMemory(t *testing.T) {
	// A source must buffer two turns, so a larger turn is an option error.
	for turn, valid := range map[int64]bool{batchSize: true, 16 * batchSize: true, 17 * batchSize: false, batchSize - 1: false} {
		_, err := buildOption(WithBufferMemory(32*batchSize), WithDiskSchedule(DiskSchedule{Scheduler: oneGroupScheduler(), TurnBytes: turn}))
		if (err == nil) != valid {
			t.Errorf("turn=%d: %v", turn, err)
		}
	}
}

// lateEncoder writes everything it was given only when it closes, as a compressor's last frames are.
type lateEncoder struct {
	bytes.Buffer
	target io.Writer
}

func (e *lateEncoder) Close() error {
	for e.Len() > 0 {
		if _, err := e.target.Write(e.Next(batchSize)); err != nil {
			return err
		}
	}
	return nil
}

type lateEncodedItem struct{ SimpleJob }

func (*lateEncodedItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return "late", func(target io.Writer) (io.WriteCloser, error) { return &lateEncoder{target: target}, nil }
}

func TestEncodedOutputWritesInTurnsUntilItsEncoderCloses(t *testing.T) {
	// The frames an encoder writes at its end still take turns, for files with and without an own stream.
	const turn = 4 * batchSize
	for name, size := range map[string]int{"large": 3 * turn, "small": batchSize / 2} {
		t.Run(name, func(t *testing.T) {
			if err := signature.WritePath(writeFiles(t, 1, 1)[0], signature.Entry{Size: 1}); err != nil {
				t.Skipf("the file system keeps no extended attributes, %v", err)
			}
			paths, output := writeFiles(t, 3, size), t.TempDir()
			engine, err := NewStream(context.Background(), func(results []Result) error {
				for _, result := range results {
					if result.Err != nil || len(result.Targets) != 1 || result.Targets[0].Err != nil {
						t.Errorf("incomplete result: %+v", result)
					}
				}
				return nil
			}, WithHashPolicy(HashRead), WithBufferMemory(16*turn),
				WithDiskSchedule(DiskSchedule{Scheduler: oneGroupScheduler(), TurnBytes: turn}))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				item := &lateEncodedItem{SimpleJob{Path: path, Dsts: []string{filepath.Join(output, filepath.Base(path))}}}
				if err := engine.Submit(item); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				want, _ := os.ReadFile(path)
				if got, err := os.ReadFile(filepath.Join(output, filepath.Base(path))); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s differs from its source, %v", filepath.Base(path), err)
				}
			}
		})
	}
}

func TestOutputsWriteInTurns(t *testing.T) {
	// Outputs of at least one turn write whole collections without overlapping another output of their
	// disk; small outputs share turns. Every output is complete, whatever the consumers' order.
	const turn = 4 * batchSize
	for name, size := range map[string]int{"large": 3*turn + batchSize/2, "small": batchSize / 2} {
		t.Run(name, func(t *testing.T) {
			paths := writeFiles(t, 12, size)
			output := t.TempDir()
			var active, overlapped atomic.Int64
			engine, err := NewStream(context.Background(), func(results []Result) error {
				for _, result := range results {
					if result.Err != nil || len(result.Targets) != 1 || result.Targets[0].Err != nil {
						t.Errorf("incomplete result: %+v", result)
					}
				}
				return nil
			}, WithHashPolicy(HashRead), WithBufferMemory(16*turn), SetFromDevice(DeviceThreads(4)), SetToDevice(DeviceThreads(4)),
				WithDiskSchedule(DiskSchedule{Scheduler: oneGroupScheduler(), TurnBytes: turn}), func(o *option) *option {
					o.wrapFilesystem = func(native transferFilesystem) transferFilesystem {
						return countingFilesystem{transferFilesystem: native, active: &active, overlapped: &overlapped}
					}
					return o
				})
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				if err := engine.Submit(&SimpleJob{Path: path, Dsts: []string{filepath.Join(output, filepath.Base(path))}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			for _, path := range paths {
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(filepath.Join(output, filepath.Base(path)))
				if err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s differs from its source, %v", filepath.Base(path), err)
				}
			}
			if name == "large" && overlapped.Load() != 0 {
				t.Errorf("%d writes overlap another output's turn", overlapped.Load())
			}
		})
	}
}

// countingFilesystem counts writes that overlap another output's write.
type countingFilesystem struct {
	transferFilesystem
	active, overlapped *atomic.Int64
}

func (f countingFilesystem) Create(job *writeJob, target targetSpec) (transferOutput, error) {
	output, err := f.transferFilesystem.Create(job, target)
	if err != nil {
		return nil, err
	}
	return countingOutput{output, f}, nil
}

type countingOutput struct {
	transferOutput
	counts countingFilesystem
}

func (o countingOutput) Write(p []byte) (int, error) {
	if o.counts.active.Add(1) > 1 {
		o.counts.overlapped.Add(1)
	}
	defer o.counts.active.Add(-1)
	return o.transferOutput.Write(p)
}

func TestDecodedSourcesHoldNoTurnWhileDecoding(t *testing.T) {
	// Each decoder waits until both files are decoding, which needs the disk's turns to pass between its
	// source reads; the files are large enough for a stream of their own.
	const turn = 4 * batchSize
	paths := writeFiles(t, 2, 2*turn)
	var decoding atomic.Int64
	both := make(chan struct{})
	engine, err := NewStream(context.Background(), func(results []Result) error {
		for _, result := range results {
			if result.Err != nil {
				t.Errorf("incomplete result: %+v", result)
			}
		}
		return nil
	}, WithHashPolicy(HashRead), WithBufferMemory(8*turn), SetFromDevice(DeviceThreads(2)), SetToDevice(DeviceThreads(2)),
		WithDiskSchedule(DiskSchedule{Scheduler: oneGroupScheduler(), TurnBytes: turn}))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		item := &decodedItem{SimpleJob: &SimpleJob{Path: path}, size: 2 * turn, decode: func(source io.Reader) (io.ReadCloser, error) {
			var once sync.Once
			return io.NopCloser(readerFunc(func(p []byte) (int, error) {
				n, err := source.Read(p)
				once.Do(func() {
					if decoding.Add(1) == 2 {
						close(both)
					}
					select {
					case <-both:
					case <-time.After(10 * time.Second):
						t.Error("one decoder keeps the disk from the other")
					}
				})
				return n, err
			})), nil
		}}
		if err := engine.Submit(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
}
