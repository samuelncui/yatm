package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// simulatedDisk is a disk whose I/O takes fake time.
type simulatedDisk struct {
	name   string
	device uint64
	active atomic.Int64
}

func (d *simulatedDisk) use(delay time.Duration) {
	d.active.Add(1)
	defer d.active.Add(-1)
	time.Sleep(delay)
}

// diskFile is a file on a simulated disk.
type diskFile struct {
	contentInfo
	device uint64
}

func (f diskFile) Sys() any {
	// Dev has another type on each system, so it takes constants alone.
	if f.device == 2 {
		return &syscall.Stat_t{Dev: 2}
	}
	return &syscall.Stat_t{Dev: 1}
}

// FuzzDiskTurnsAreHeldOnlyForIO copies a random mix of files, from empty ones to several turns, between
// simulated disks: a turn of a disk is never held while no I/O on it is in progress, whatever its files wait
// for, and every run ends. Fuzzing it tries further seeds.
func FuzzDiskTurnsAreHeldOnlyForIO(f *testing.F) {
	for seed := range uint64(100) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		synctest.Test(t, func(t *testing.T) { copyBetweenSimulatedDisks(t, rand.New(rand.NewPCG(seed, 0))) })
	})
}

func copyBetweenSimulatedDisks(t *testing.T, r *rand.Rand) {
	// Settings give a turn in whole MiB; the option takes any size.
	memory := MinBufferMemory + r.Int64N(16*batchSize)
	turn := batchSize + r.Int64N(memory/2-batchSize+1)
	if r.IntN(4) != 0 {
		turn = turn / batchSize * batchSize
	}
	disks := make([]*simulatedDisk, 1+r.IntN(2))
	for i := range disks {
		disks[i] = &simulatedDisk{name: fmt.Sprintf("disk-%d", i+1), device: uint64(i + 1)}
	}
	scheduler := NewScheduler(newGrouper(
		func(path string) (uint64, error) {
			if strings.Contains(path, "/disk-2/") {
				return 2, nil
			}
			return 1, nil
		},
		func(_ string, device uint64) (Group, error) { return Group{Key: fmt.Sprintf("disk-%d", device)}, nil },
	))
	source, target := DeviceThreads(1+r.IntN(8)), DeviceThreads(1+r.IntN(8))
	if r.IntN(4) == 0 {
		source = LinearDevice(true)
	}
	linear := r.IntN(3) != 0
	if linear {
		target = LinearDevice(true)
	}
	policy := HashOff
	if r.IntN(4) == 0 {
		policy = HashRead
	}
	c := newTestStream(t, WithLogger(benchmarkLogger), WithHashPolicy(policy), WithBufferMemory(memory),
		SetFromDevice(source), SetToDevice(target), WithDiskSchedule(DiskSchedule{Scheduler: scheduler, TurnBytes: turn}))

	// Every file has a speed of its own, a few fail while they are read, created or written, and a few pass
	// through a decoder or an encoder.
	const files = 16
	type outcome struct {
		size, written int64
		create, write error
		disk          *simulatedDisk
		delay         time.Duration
	}
	outcomes := make([]*outcome, files)
	failed := errors.New("injected failure")
	prepared := make(chan *writeJob, files)
	for i := range outcomes {
		var size int64
		switch r.IntN(6) {
		case 0:
		case 1:
			size = r.Int64N(batchSize)
		case 2:
			size = (1 + r.Int64N(4)) * batchSize
		case 3:
			size = r.Int64N(turn)
		default:
			size = r.Int64N(4 * turn)
		}
		disk, delay := disks[r.IntN(len(disks))], time.Duration(r.IntN(4))*time.Millisecond
		reader := &generatedReader{remaining: size, read: func(int) { disk.use(delay) }}
		out := &outcome{size: size, disk: disks[r.IntN(len(disks))], delay: time.Duration(r.IntN(4)) * time.Millisecond}
		outcomes[i] = out
		job := preparedFixture(c, uint64(i), size, fmt.Sprintf("/%s/target-%d", out.disk.name, i), reader)
		job.path, job.outputs[0].device = fmt.Sprintf("/%s/source-%d", disk.name, i), out.disk.name
		job.stat.info = diskFile{contentInfo: contentInfo{name: job.path, size: size, mode: 0o600}, device: disk.device}
		switch r.IntN(24) {
		case 0:
			job.reader = &cutReader{ReadCloser: reader, after: r.Int64N(size + 1), err: failed}
			out.write = failed
		case 1:
			out.create = failed
		case 2:
			out.write = failed
		case 3, 4:
			job.decode = func(source io.Reader) (io.ReadCloser, error) { return io.NopCloser(source), nil }
		case 5, 6:
			job.encode = func(target io.Writer) (io.WriteCloser, error) { return nopWriteCloser{target}, nil }
		}
		prepared <- job
	}
	close(prepared)
	c.filesystem = pipelineFilesystem{create: func(job *writeJob, _ targetSpec) (transferOutput, error) {
		out := outcomes[job.order]
		if out.create != nil {
			return nil, out.create
		}
		return &pipelineOutput{write: func(p []byte) (int, error) {
			// A linear target is a device of its own.
			if linear {
				time.Sleep(out.delay)
			} else {
				out.disk.use(out.delay)
			}
			if out.write != nil {
				return 0, out.write
			}
			out.written += int64(len(p))
			return len(p), nil
		}}, nil
	}}

	// Whenever everything waits, a held turn belongs to I/O in progress.
	idle := func(when string) {
		scheduler.mu.Lock()
		defer scheduler.mu.Unlock()
		for _, disk := range disks {
			if held := scheduler.tokens[disk.name]; held != nil && holder(held) != nil && disk.active.Load() == 0 {
				t.Errorf("a turn of %s is held without I/O %s, turn=%d memory=%d", disk.name, when, turn, memory)
			}
		}
	}
	finished, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for !t.Failed() {
			synctest.Wait()
			idle("during the run")
			select {
			case <-finished:
				return
			case <-time.After(500 * time.Microsecond):
			}
		}
	}()

	// Every file ends, with all of its bytes unless a failure was injected into it.
	out, limit := c.copy(context.Background(), prepared), time.After(time.Hour)
	for settled := 0; settled < files; settled++ {
		select {
		case job := <-out:
			result, want := job.result(), outcomes[job.order]
			err := errors.Join(result.Err, result.Targets[0].Err)
			if want.create == nil && want.write == nil && (err != nil || want.written != want.size) {
				t.Errorf("file %d wrote %d of %d bytes, %v", job.order, want.written, want.size, err)
			}
		case <-limit:
			t.Errorf("the run stands still, %d of %d files ended, turn=%d memory=%d", settled, files, turn, memory)
			c.stopHard()
			settled = files
		}
	}
	for range out {
	}
	close(finished)
	<-watched
	idle("after the run")
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// cutReader fails once it has read a number of bytes.
type cutReader struct {
	io.ReadCloser
	after int64
	err   error
}

func (r *cutReader) Read(p []byte) (int, error) {
	if r.after == 0 {
		return 0, r.err
	}
	n, err := r.ReadCloser.Read(p[:min(int64(len(p)), r.after)])
	r.after -= int64(n)
	return n, err
}
