package transfer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sync/errgroup"
)

const (
	// benchIOSize is the size of each read or write request.
	benchIOSize = 1 << 20
	// benchTapeRate is the rate in bytes per second at which the simulated Tape drains its buffer.
	benchTapeRate = 140e6
	// benchReaders and benchWriters are the streams that share the disk with the Tape feed.
	benchReaders, benchWriters = 2, 2
)

// BenchmarkScheduler measures the Scheduler on real directories; it skips unless
// YATM_TRANSFER_SCHED_DIRS lists them. Run it on Linux:
//
//	YATM_TRANSFER_SCHED_DIRS=/mnt/disk1/bench,/mnt/disk2/bench YATM_TRANSFER_SCHED_TURNS=32,64,128,256,512 \
//	go test ./internal/transfer -run '^$' -bench '^BenchmarkScheduler$' -benchtime=1x -count=1 -timeout=0
//
// Environment:
//   - YATM_TRANSFER_SCHED_DIRS: comma-separated directories. The first holds the shared case; the parallel
//     case also needs a second one on another disk.
//   - YATM_TRANSFER_SCHED_TURNS: candidate turn sizes in MiB, default 64.
//   - YATM_TRANSFER_SCHED_FILE_MIB: size of each test file in MiB, default 4096.
//   - YATM_TRANSFER_SCHED_SECONDS: length of each measurement, default 30.
//   - YATM_TRANSFER_SCHED_TAPE_WEIGHT: weight of the Tape-feed stream, default 16.
//   - YATM_TRANSFER_SCHED_TAPE_TURNS: buffer of the Tape-feed stream in turns, default 4. The Tape drains
//     the buffer while the feed waits for another stream's turn and then reads its own, so two turns run
//     dry on a disk not much faster than the Tape.
//
// shared/turn=N: on the first directory, two readers and two writers, each on its own file, share the disk
// with a Tape-feed stream that reads its file into a buffer drained at 140 MB/s. It reports
// the Tape drain rate, the share of time the buffer ran dry, the other streams' rates and the Tape's
// share of turns, for each turn size.
//
// parallel/turn=N: one reader on each of the first two directories, first alone and then together,
// with the first turn size; the ratio of the joint rate to the sum of the lone rates shows whether the
// groups run in parallel.
//
// The benchmark writes three files of the file size to the first directory and one to the second, plus
// the writers' files, and removes them at the end. Each shared case takes about one measurement length
// and the parallel case three. Reads and writes bypass the page cache with O_DIRECT on Linux, so each
// turn reaches the disk during the turn. Elsewhere, and on a filesystem that refuses or ignores O_DIRECT
// (tmpfs refuses it; ZFS before OpenZFS 2.3 serves it through the ARC), the rates include cache effects
// and the log says so where the refusal is visible.
func BenchmarkScheduler(b *testing.B) {
	dirs := strings.FieldsFunc(os.Getenv("YATM_TRANSFER_SCHED_DIRS"), func(r rune) bool { return r == ',' })
	if len(dirs) == 0 {
		b.Skip("set YATM_TRANSFER_SCHED_DIRS to run the scheduler benchmark on real directories")
	}
	turns := envInts(b, "YATM_TRANSFER_SCHED_TURNS", []int{64})
	fileSize := int64(envInts(b, "YATM_TRANSFER_SCHED_FILE_MIB", []int{4096})[0]) << 20
	seconds := time.Duration(envInts(b, "YATM_TRANSFER_SCHED_SECONDS", []int{30})[0]) * time.Second
	tapeWeight := envInts(b, "YATM_TRANSFER_SCHED_TAPE_WEIGHT", []int{16})[0]
	tapeTurns := envInts(b, "YATM_TRANSFER_SCHED_TAPE_TURNS", []int{4})[0]

	// Create the test files once for every case; each directory gets a fresh subdirectory.
	work := make([]string, len(dirs))
	for i, dir := range dirs {
		sub, err := os.MkdirTemp(dir, "yatm-sched-bench-")
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { os.RemoveAll(sub) })
		work[i] = sub
		b.Logf("group of %s: %s", dir, groupOf(b, sub).Description)
	}
	for i := range benchReaders {
		prefill(b, filepath.Join(work[0], fmt.Sprintf("reader%d", i)), fileSize)
	}
	prefill(b, filepath.Join(work[0], "tape"), fileSize)
	if len(work) > 1 {
		prefill(b, filepath.Join(work[1], "reader0"), fileSize)
	}

	for _, turn := range turns {
		b.Run(fmt.Sprintf("shared/turn=%dMiB", turn), func(b *testing.B) {
			benchShared(b, work[0], int64(turn)<<20, fileSize, seconds, tapeWeight, tapeTurns)
		})
	}
	if len(work) < 2 {
		b.Log("parallel case skipped: YATM_TRANSFER_SCHED_DIRS lists one directory")
		return
	}
	b.Run(fmt.Sprintf("parallel/turn=%dMiB", turns[0]), func(b *testing.B) {
		benchParallel(b, work[0], work[1], int64(turns[0])<<20, fileSize, seconds)
	})
}

// benchShared runs the shared case on one directory.
func benchShared(b *testing.B, dir string, turn, fileSize int64, seconds time.Duration, tapeWeight, tapeTurns int) {
	// Open the streams: readers, writers and the Tape feed with its buffer.
	sched := NewScheduler(NewGrouper())
	feed := newTapeFeed(turn, tapeTurns)
	var workers []*benchWorker
	for i := range benchReaders {
		workers = append(workers, openWorker(b, sched, turn, filepath.Join(dir, fmt.Sprintf("reader%d", i)), fileSize, false, 1))
	}
	for i := range benchWriters {
		workers = append(workers, openWorker(b, sched, turn, filepath.Join(dir, fmt.Sprintf("writer%d", i)), fileSize, true, 1))
	}
	tape := openWorker(b, sched, turn, filepath.Join(dir, "tape"), fileSize, false, tapeWeight)
	tape.feed = feed
	workers = append(workers, tape)

	// Run one window; the Tape's rate and dry time count only inside it.
	window := measure(b, workers, seconds, feed)
	tapeRate := float64(feed.windowDrained) / window.Seconds()
	dry := 100 * feed.windowStalled.Seconds() / window.Seconds()

	// Report the rates in MB/s and the Tape's share of turns.
	var readers, writers, total float64
	var allTurns int64
	for _, w := range workers {
		rate := float64(w.windowBytes) / window.Seconds() / 1e6
		total += rate
		allTurns += w.windowTurns
		switch {
		case w.feed != nil:
		case w.write:
			writers += rate
		default:
			readers += rate
		}
	}
	tapeShare := 100 * float64(tape.windowTurns) / float64(max(allTurns, 1))
	b.ReportMetric(tapeRate/1e6, "tape-MB/s")
	b.ReportMetric(dry, "tape-dry-%")
	b.ReportMetric(tapeShare, "tape-turn-%")
	b.ReportMetric(readers/benchReaders, "reader-MB/s")
	b.ReportMetric(writers/benchWriters, "writer-MB/s")
	b.ReportMetric(total, "disk-MB/s")
	b.Logf("shared turn_mib=%d tape_weight=%d tape_turns=%d window_s=%.1f tape_mbps=%.1f tape_dry_pct=%.2f tape_turn_pct=%.1f reader_mbps=%.1f writer_mbps=%.1f disk_mbps=%.1f",
		turn>>20, tapeWeight, tapeTurns, window.Seconds(), tapeRate/1e6, dry, tapeShare, readers/benchReaders, writers/benchWriters, total)
}

// benchParallel runs one reader on each directory, alone and then together.
func benchParallel(b *testing.B, dirA, dirB string, turn, fileSize int64, seconds time.Duration) {
	if group := groupOf(b, dirA); group.Key == groupOf(b, dirB).Key {
		b.Fatalf("both directories are in one disk group (%s); give directories on different disks", group.Description)
	}
	rate := func(dirs ...string) float64 {
		sched := NewScheduler(NewGrouper())
		var workers []*benchWorker
		for _, dir := range dirs {
			workers = append(workers, openWorker(b, sched, turn, filepath.Join(dir, "reader0"), fileSize, false, 1))
		}
		window := measure(b, workers, seconds, nil)
		var total float64
		for _, w := range workers {
			total += float64(w.windowBytes) / window.Seconds() / 1e6
		}
		return total
	}
	a, c := rate(dirA), rate(dirB)
	together := rate(dirA, dirB)
	ratio := together / (a + c)
	b.ReportMetric(a, "a-MB/s")
	b.ReportMetric(c, "b-MB/s")
	b.ReportMetric(together, "together-MB/s")
	b.ReportMetric(ratio, "parallel-ratio")
	b.Logf("parallel turn_mib=%d a_mbps=%.1f b_mbps=%.1f together_mbps=%.1f parallel_ratio=%.2f", turn>>20, a, c, together, ratio)
}

// measure runs the workers and, if set, the Tape feed's drain until one measurement window has passed,
// sets each worker's window counters and returns the window's length.
func measure(b *testing.B, workers []*benchWorker, seconds time.Duration, feed *tapeFeed) time.Duration {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g, gctx := errgroup.WithContext(ctx)
	for _, w := range workers {
		g.Go(func() error { return w.run(gctx) })
	}

	// The Tape starts once its buffer first fills, as a drive starts once data is ready, and the window
	// starts with it; if the disk never fills the buffer, both start after one window length.
	if feed != nil {
		select {
		case <-feed.full:
		case <-time.After(seconds):
			b.Logf("the Tape buffer did not fill within %s; draining from now", seconds)
		case <-gctx.Done():
		}
		g.Go(func() error { feed.drain(gctx); return nil })
	}
	startBytes, startTurns := make([]int64, len(workers)), make([]int64, len(workers))
	for i, w := range workers {
		startBytes[i], startTurns[i] = w.bytes.Load(), w.turns.Load()
	}
	start := time.Now()
	if feed != nil {
		feed.startWindow()
	}

	// Close the window, then stop every stream.
	select {
	case <-time.After(seconds):
	case <-gctx.Done():
	}
	window := time.Since(start)
	for i, w := range workers {
		w.windowBytes, w.windowTurns = w.bytes.Load()-startBytes[i], w.turns.Load()-startTurns[i]
	}
	if feed != nil {
		feed.endWindow()
	}
	cancel()
	if err := g.Wait(); err != nil {
		b.Fatal(err)
	}
	return window
}

// benchWorker is one stream doing sequential I/O on its own file, wrapping at the file's end.
type benchWorker struct {
	stream *Stream
	file   *os.File
	size   int64
	write  bool
	feed   *tapeFeed // set for the Tape feed, which reads only while its buffer has room for a turn
	buf    []byte
	offset int64

	bytes, turns             atomic.Int64
	windowBytes, windowTurns int64
}

// openWorker opens a stream and its file, without the page cache where the filesystem allows.
func openWorker(b *testing.B, sched *Scheduler, turn int64, path string, size int64, write bool, weight int) *benchWorker {
	b.Helper()
	stream, err := sched.Stream(path, weight, turn)
	if err != nil {
		b.Fatal(err)
	}
	flag := os.O_RDONLY
	if write {
		flag = os.O_RDWR | os.O_CREATE | os.O_TRUNC
	}
	file, direct, err := openDirect(path, flag)
	if err != nil {
		b.Fatal(err)
	}
	if !direct {
		b.Logf("%s: page cache not bypassed; rates include cache effects", path)
	}
	b.Cleanup(func() { file.Close() })
	return &benchWorker{stream: stream, file: file, size: size, write: write, buf: alignedBuffer(benchIOSize)}
}

// run takes turns until ctx ends and does each turn's budget of I/O.
func (w *benchWorker) run(ctx context.Context) error {
	defer w.stream.Close()
	for {
		if w.feed != nil && !w.feed.waitRoom(ctx) {
			return nil
		}
		budget, err := w.stream.Turn(ctx)
		if err != nil {
			return nil
		}

		// One turn of sequential I/O.
		for done := int64(0); done < budget; done += benchIOSize {
			if w.offset >= w.size {
				w.offset = 0
			}
			if err := w.io(); err != nil {
				return err
			}
			w.offset += benchIOSize
			w.bytes.Add(benchIOSize)
		}
		w.turns.Add(1)

		// A full Tape buffer leaves nothing to do until the drain frees a turn.
		if w.feed != nil && !w.feed.add(budget) {
			w.stream.Release()
		}
	}
}

func (w *benchWorker) io() error {
	if w.write {
		_, err := w.file.WriteAt(w.buf, w.offset)
		return err
	}
	_, err := w.file.ReadAt(w.buf, w.offset)
	return err
}

// tapeFeed is the simulated Tape's buffer, counted in bytes.
type tapeFeed struct {
	turn, capacity int64
	full           chan struct{} // closed when the buffer first fills

	mu       sync.Mutex
	cond     *sync.Cond
	buffered int64
	filled   bool
	inWindow bool
	drained  int64         // bytes drained in the window
	stalled  time.Duration // window time in which the buffer could not supply the drain

	windowDrained int64
	windowStalled time.Duration
}

func newTapeFeed(turn int64, turns int) *tapeFeed {
	f := &tapeFeed{turn: turn, capacity: int64(turns) * turn, full: make(chan struct{})}
	f.cond = sync.NewCond(&f.mu)
	return f
}

// waitRoom waits until the buffer has room for a turn and reports whether ctx is still live.
func (f *tapeFeed) waitRoom(ctx context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for f.capacity-f.buffered < f.turn && ctx.Err() == nil {
		f.cond.Wait()
	}
	return ctx.Err() == nil
}

// add stores one turn's bytes and reports whether room for another turn remains.
func (f *tapeFeed) add(n int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buffered += n
	if f.buffered >= f.capacity && !f.filled {
		f.filled = true
		close(f.full)
	}
	return f.capacity-f.buffered >= f.turn
}

// drain removes bytes at the Tape rate every 10 ms until ctx ends; a tick the buffer cannot supply in
// full counts as stalled. Its last wake-up holds the lock, so a feed about to wait cannot miss it.
func (f *tapeFeed) drain(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	defer func() {
		f.mu.Lock()
		f.cond.Broadcast()
		f.mu.Unlock()
	}()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			dt := now.Sub(last)
			last = now
			want := int64(benchTapeRate * dt.Seconds())
			f.mu.Lock()
			got := min(want, f.buffered)
			f.buffered -= got
			if f.inWindow {
				f.drained += got
				if got < want {
					f.stalled += dt
				}
			}
			f.mu.Unlock()
			f.cond.Broadcast()
		}
	}
}

func (f *tapeFeed) startWindow() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inWindow = true
}

func (f *tapeFeed) endWindow() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inWindow = false
	f.windowDrained, f.windowStalled = f.drained, f.stalled
}

// prefill writes size bytes of incompressible data to path, so compressing filesystems store it all.
func prefill(b *testing.B, path string, size int64) {
	b.Helper()
	file, _, err := openDirect(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		b.Fatal(err)
	}
	defer file.Close()
	buf := alignedBuffer(benchIOSize)
	var seed [32]byte
	copy(seed[:], filepath.Base(path))
	rng := rand.NewChaCha8(seed)
	for offset := int64(0); offset < size; offset += benchIOSize {
		rng.Read(buf)
		if _, err := file.WriteAt(buf, offset); err != nil {
			b.Fatal(err)
		}
	}
}

// alignedBuffer returns size bytes starting at a 4096-byte boundary, as O_DIRECT requires.
func alignedBuffer(size int) []byte {
	buf := make([]byte, size+4096)
	offset := int(-uintptr(unsafe.Pointer(&buf[0])) & 4095)
	return buf[offset : offset+size : offset+size]
}

// groupOf returns the disk group of a directory.
func groupOf(b *testing.B, dir string) Group {
	b.Helper()
	group, err := NewGrouper().Group(dir)
	if err != nil {
		b.Fatal(err)
	}
	return group
}

// envInts parses a comma-separated list of positive integers, or returns def when the variable is unset.
func envInts(b *testing.B, name string, def []int) []int {
	b.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	var values []int
	for _, field := range strings.Split(raw, ",") {
		value, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || value <= 0 {
			b.Fatalf("%s: %q is not a positive integer", name, field)
		}
		values = append(values, value)
	}
	return values
}
