package transfer

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testTurn is the turn size of the simulated streams.
const testTurn = 1 << 20

// oneGroupScheduler returns a Scheduler whose paths all share one disk group.
func oneGroupScheduler() *Scheduler {
	grouper := newGrouper(
		func(string) (uint64, error) { return 1, nil },
		func(string, uint64) (Group, error) { return Group{Key: "disk:sda", Description: "disk sda"}, nil },
	)
	return NewScheduler(grouper)
}

// openStream opens a stream on sched or fails the test.
func openStream(t *testing.T, sched *Scheduler, name string, weight int) *Stream {
	t.Helper()
	s, err := sched.Stream(name, weight, testTurn)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// holder returns the stream holding the token, under its lock.
func holder(tok *token) *Stream {
	tok.mu.Lock()
	defer tok.mu.Unlock()
	return tok.holder
}

// queued reports whether s waits for the token now.
func queued(s *Stream) bool {
	s.token.mu.Lock()
	defer s.token.mu.Unlock()
	return slices.Contains(s.token.waiting, s)
}

// waitQueued waits until s waits for the token and reports whether it did in time.
func waitQueued(s *Stream) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Microsecond) {
		if queued(s) {
			return true
		}
	}
	return false
}

// turnAsync asks for a turn from a new goroutine and returns the result channel once s is queued.
func turnAsync(t *testing.T, ctx context.Context, s *Stream) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := s.Turn(ctx)
		done <- err
	}()
	if !waitQueued(s) {
		t.Fatal("stream never queued for the token")
	}
	return done
}

// result waits for a turnAsync result.
func result(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("turn never returned")
		return nil
	}
}

// simStream is a stream of a deterministic simulation. It takes turns turns, asking for the next while
// it holds the token, then opens next, if any, in its place and closes.
type simStream struct {
	name   string
	weight int
	turns  int
	next   *simStream
}

// simulate runs streams on one disk group and returns their names in turn order. The streams queue one
// at a time in order before the first pass, and a successor queues before its predecessor closes, so
// every pass chooses among the same streams on every run. Each turn checks that it runs alone and keeps
// the token until it ends.
func simulate(t *testing.T, streams ...*simStream) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sched := oneGroupScheduler()

	// Hold the token while the streams queue.
	gate := openStream(t, sched, "gate", 1)
	if _, err := gate.Turn(ctx); err != nil {
		t.Fatal(err)
	}

	// Only the holder of the token appends to order; the token's hand-off orders the appends.
	var (
		order  []string
		inTurn atomic.Int32
		wg     sync.WaitGroup
		start  func(sim *simStream) bool
	)
	run := func(sim *simStream, s *Stream) {
		defer wg.Done()
		for range sim.turns {
			if _, err := s.Turn(ctx); err != nil {
				t.Errorf("%s: turn failed: %v", sim.name, err)
				s.Close()
				return
			}
			if inTurn.Add(1) != 1 {
				t.Errorf("%s: another stream runs during its turn", sim.name)
			}
			order = append(order, sim.name)
			runtime.Gosched()
			if holder(s.token) != s {
				t.Errorf("%s: lost the token before its turn ended", sim.name)
			}
			inTurn.Add(-1)
		}
		if sim.next != nil && !start(sim.next) {
			t.Errorf("%s: successor never queued", sim.name)
		}
		s.Close()
	}
	start = func(sim *simStream) bool {
		s, err := sched.Stream(sim.name, sim.weight, testTurn)
		if err != nil {
			t.Error(err)
			return false
		}
		wg.Add(1)
		go run(sim, s)
		return waitQueued(s)
	}

	// Queue every stream in order, then let the token go.
	for _, sim := range streams {
		if !start(sim) {
			t.Fatalf("%s never queued", sim.name)
		}
	}
	gate.Close()
	wg.Wait()
	return order
}

// count returns how often each name appears in order.
func count(order []string) map[string]int {
	counts := make(map[string]int)
	for _, name := range order {
		counts[name]++
	}
	return counts
}

func TestSchedulerTokenTurns(t *testing.T) {
	t.Run("weights", func(t *testing.T) {
		// Every five turns hold one of a, one of b and three of c, and c never takes three in a row.
		order := simulate(t,
			&simStream{name: "a", weight: 1, turns: 1000},
			&simStream{name: "b", weight: 1, turns: 1000},
			&simStream{name: "c", weight: 3, turns: 3000},
		)
		if len(order) != 5000 {
			t.Fatalf("%d turns, want 5000", len(order))
		}
		for i := 0; i < len(order); i += 5 {
			if got := count(order[i : i+5]); got["a"] != 1 || got["b"] != 1 || got["c"] != 3 {
				t.Fatalf("turns %d-%d are %v, want one a, one b and three c", i, i+4, order[i:i+5])
			}
		}
		run := 0
		for i, name := range order {
			if name != "c" {
				run = 0
				continue
			}
			if run++; run > 2 {
				t.Fatalf("c takes three turns in a row at %d", i)
			}
		}
	})

	t.Run("skip", func(t *testing.T) {
		// b stops asking after 10 turns; the token then alternates a and c at 1:3 without waiting for b.
		order := simulate(t,
			&simStream{name: "a", weight: 1, turns: 400},
			&simStream{name: "b", weight: 1, turns: 10},
			&simStream{name: "c", weight: 3, turns: 1200},
		)
		last := -1
		for i, name := range order {
			if name == "b" {
				last = i
			}
		}
		if got := count(order)["b"]; got != 10 || last >= 50 {
			t.Fatalf("b took %d turns, the last at %d; want 10 within the first 50", got, last)
		}
		window := order[last+1 : last+1+400]
		if got := count(window); got["a"] < 99 || got["a"] > 101 {
			t.Fatalf("after b stopped a took %d of 400 turns, want 100±1", got["a"])
		}
	})

	t.Run("no starvation", func(t *testing.T) {
		// A weight-1 stream beside a weight-50 one waits at most 51 turns.
		order := simulate(t,
			&simStream{name: "a", weight: 1, turns: 20},
			&simStream{name: "z", weight: 50, turns: 5000},
		)
		prev := -1
		for i, name := range order {
			if name != "a" {
				continue
			}
			if i-prev > 51 {
				t.Fatalf("a waited %d turns before turn %d", i-prev-1, i)
			}
			prev = i
		}
	})

	t.Run("release", func(t *testing.T) {
		// A released stream is skipped until it asks again; then it takes the next turn, since its credit
		// ties with the holder's and it asked first.
		ctx := context.Background()
		sched := oneGroupScheduler()
		s1, s2 := openStream(t, sched, "s1", 1), openStream(t, sched, "s2", 1)
		if _, err := s1.Turn(ctx); err != nil {
			t.Fatal(err)
		}
		done := turnAsync(t, ctx, s2)
		s1.Release()
		if err := result(t, done); err != nil || holder(s2.token) != s2 {
			t.Fatalf("s2 did not take the released token: %v", err)
		}
		if _, err := s2.Turn(ctx); err != nil || holder(s2.token) != s2 {
			t.Fatalf("s2 did not keep the token while s1 is idle: %v", err)
		}
		done1, done2 := turnAsync(t, ctx, s1), turnAsync(t, ctx, s2)
		if err := result(t, done1); err != nil || holder(s1.token) != s1 {
			t.Fatalf("s1 did not get a turn after asking again: %v", err)
		}
		s1.Close()
		if err := result(t, done2); err != nil {
			t.Fatal(err)
		}
		s2.Close()
	})

	t.Run("cancel", func(t *testing.T) {
		ctx := context.Background()
		sched := oneGroupScheduler()
		h, w, x := openStream(t, sched, "h", 1), openStream(t, sched, "w", 1), openStream(t, sched, "x", 1)
		if _, err := h.Turn(ctx); err != nil {
			t.Fatal(err)
		}

		// A canceled wait leaves the queue and never takes the token.
		wctx, wcancel := context.WithCancel(ctx)
		done := turnAsync(t, wctx, w)
		wcancel()
		if err := result(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait returned %v", err)
		}
		if queued(w) {
			t.Fatal("canceled stream still queued")
		}
		h.Release()
		if got := holder(h.token); got != nil {
			t.Fatalf("token passed to %p after the only waiter canceled", got)
		}

		// A canceled turn asked by the holder releases the token to the next waiter.
		if _, err := h.Turn(ctx); err != nil {
			t.Fatal(err)
		}
		done = turnAsync(t, ctx, x)
		if _, err := h.Turn(wctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("holder's canceled turn returned %v", err)
		}
		if err := result(t, done); err != nil || holder(x.token) != x {
			t.Fatalf("x did not take the token the holder gave up: %v", err)
		}

		// A canceled turn of a stream that does not hold the token does not queue it.
		if _, err := w.Turn(wctx); !errors.Is(err, context.Canceled) || queued(w) {
			t.Fatalf("canceled turn returned %v or queued the stream", err)
		}
	})

	t.Run("close", func(t *testing.T) {
		// Closing the holder passes the token on; the closed stream takes no more turns.
		ctx := context.Background()
		sched := oneGroupScheduler()
		h, w := openStream(t, sched, "h", 1), openStream(t, sched, "w", 1)
		if _, err := h.Turn(ctx); err != nil {
			t.Fatal(err)
		}
		done := turnAsync(t, ctx, w)
		h.Close()
		if err := result(t, done); err != nil || holder(w.token) != w {
			t.Fatalf("w did not take the token of the closed holder: %v", err)
		}
		if _, err := h.Turn(ctx); !errors.Is(err, ErrClosed) {
			t.Fatalf("turn of a closed stream returned %v", err)
		}
		h.Close()
		if holder(w.token) != w {
			t.Fatal("closing a stream twice took the token from its holder")
		}
	})

	t.Run("groups", func(t *testing.T) {
		// Streams of different groups hold their tokens at the same time.
		grouper := newGrouper(
			func(path string) (uint64, error) { return uint64(len(path)), nil },
			func(path string, _ uint64) (Group, error) { return Group{Key: path}, nil },
		)
		sched := NewScheduler(grouper)
		a, b := openStream(t, sched, "/a", 1), openStream(t, sched, "/bb", 1)
		for _, s := range []*Stream{a, b} {
			budget, err := s.Turn(context.Background())
			if err != nil || budget != testTurn {
				t.Fatalf("turn returned %d, %v; want %d", budget, err, testTurn)
			}
		}
		if holder(a.token) != a || holder(b.token) != b {
			t.Fatal("streams of two groups do not hold their tokens together")
		}
	})
}

func TestSchedulerParityShards(t *testing.T) {
	const k, m, tapeWeight = 4, 2, 4

	t.Run("steady", func(t *testing.T) {
		// One stream per shard file beside the Tape-feed stream: while every shard stream is active, each
		// ten turns hold four Tape turns.
		sims := []*simStream{{name: "tape", weight: tapeWeight, turns: 1000}}
		for i := range k + m {
			sims = append(sims, &simStream{name: fmt.Sprintf("shard%d", i), weight: 1, turns: 100})
		}
		order := simulate(t, sims...)
		for i := 0; i < 900; i += k + m + tapeWeight {
			if got := count(order[i : i+k+m+tapeWeight])["tape"]; got != tapeWeight {
				t.Fatalf("turns %d-%d hold %d Tape turns, want %d", i, i+k+m+tapeWeight-1, got, tapeWeight)
			}
		}
	})

	t.Run("per file", func(t *testing.T) {
		// Each shard file is its own stream, opened when the previous file of its position closes, for
		// twenty parity groups. While every shard position is active the Tape-feed stream keeps its 4/10.
		const files, turns = 20, 6
		sims := []*simStream{{name: "tape", weight: tapeWeight, turns: 1000}}
		for i := range k + m {
			var chain *simStream
			for range files {
				chain = &simStream{name: fmt.Sprintf("shard%d", i), weight: 1, turns: turns, next: chain}
			}
			sims = append(sims, chain)
		}
		order := simulate(t, sims...)

		// The window ends at the first shard position to finish.
		end, seen := 0, make(map[string]int)
		for i, name := range order {
			if seen[name]++; name != "tape" && seen[name] == files*turns {
				end = i + 1
				break
			}
		}
		got := count(order[:end])["tape"]
		want := end * tapeWeight / (k + m + tapeWeight)
		if got < want-1 || got > want+1 {
			t.Fatalf("Tape took %d of %d turns, want %d±1", got, end, want)
		}
	})
}
