package parity

import "testing"

// scratch tracks the shard files of a simulated series' scratch directories and their peaks.
type scratch struct {
	t      *testing.T
	p      Params
	data   map[DataShard]bool
	parity map[ParityShard]bool

	peakData, peakParity, peakShared int
}

func newScratch(t *testing.T, p Params) *scratch {
	return &scratch{t: t, p: p, data: map[DataShard]bool{}, parity: map[ParityShard]bool{}}
}

// observe updates the peaks with the current file counts.
func (s *scratch) observe() {
	s.peakData = max(s.peakData, len(s.data))
	s.peakParity = max(s.peakParity, len(s.parity))
	s.peakShared = max(s.peakShared, len(s.data)+len(s.parity))
}

// resetPeaks starts a new phase's peaks from the current state.
func (s *scratch) resetPeaks() {
	s.peakData, s.peakParity, s.peakShared = 0, 0, 0
	s.observe()
}

// register writes parity shards to a member or closing Media and deletes their local copies.
func (s *scratch) register(shards []ParityShard) {
	for _, ps := range shards {
		if !s.parity[ps] {
			s.t.Fatalf("%v is written but not in scratch", ps)
		}
		delete(s.parity, ps)
	}
}

// writeData appends member's k data shards, one file each.
func (s *scratch) writeData(member int) {
	for j := 1; j <= s.p.K; j++ {
		s.data[DataShard{Member: member, Index: j}] = true
		s.observe()
	}
}

// compute computes group g's parity shards one after another, then deletes its data shard files;
// positions on members after last and before 1 count as zeros and have no file.
func (s *scratch) compute(g, last int) {
	var files []DataShard
	for _, d := range s.p.GroupData(g) {
		if d.Member < 1 || d.Member > last {
			continue
		}
		if !s.data[d] {
			s.t.Fatalf("group %d needs %v, which is not in scratch", g, d)
		}
		files = append(files, d)
	}
	for r := 1; r <= s.p.M; r++ {
		s.parity[ParityShard{Group: g, Index: r}] = true
		s.observe()
	}
	for _, d := range files {
		delete(s.data, d)
	}
}

// scratchPeaks is the most shard files each scratch directory of an open series holds, counted in shards.
type scratchPeaks struct {
	data, parity, closingParity, shared, betweenMembers int
}

func TestScratchPeaks(t *testing.T) {
	// The formulas are those of the Media series architecture document.
	for _, p := range []Params{{K: 4, M: 2}, {K: 6, M: 2}, {K: 6, M: 3}, {K: 8, M: 3}} {
		t.Run(name(p), func(t *testing.T) {
			observed, closingShared := simulateScratch(t, p, 3*(p.K+p.M))
			k, m := p.K, p.M
			if want := (scratchPeaks{
				data: k * (k + 1) / 2, parity: m * (m + 1) / 2, closingParity: m*k + m*(m-1)/2,
				shared: k*(k+1)/2 + m*(m+1)/2, betweenMembers: k*(k-1)/2 + m*(m+1)/2,
			}); observed != want {
				t.Fatalf("observed peaks %+v, formulas %+v", observed, want)
			}
			if closingShared > observed.shared {
				t.Fatalf("one shared directory holds %d shards when closing, above the ordinary peak %d",
					closingShared, observed.shared)
			}
		})
	}

	// Closing stays within the ordinary shared peak exactly when k is 1 or at least 2m−2.
	for k := 1; k <= 8; k++ {
		for m := 1; m <= 4; m++ {
			p := Params{K: k, M: m}
			observed, closingShared := simulateScratch(t, p, 3*(k+m))
			if within := closingShared <= observed.shared; within != (k == 1 || k >= 2*m-2) {
				t.Errorf("%s: closing shared peak %d, ordinary %d", name(p), closingShared, observed.shared)
			}
		}
	}
}

// simulateScratch writes members back to back, then closes the series. It returns the observed peaks
// and the shared directory's peak while closing.
func simulateScratch(t *testing.T, p Params, members int) (scratchPeaks, int) {
	t.Helper()
	s := newScratch(t, p)
	var observed scratchPeaks
	for i := 1; i <= members; i++ {
		// The member waits for the previous group, writes its parity area and is registered.
		observed.betweenMembers = max(observed.betweenMembers, len(s.data)+len(s.parity))
		s.register(p.MemberParity(i))

		// It writes its data area, is sealed and completes group i.
		s.writeData(i)
		s.compute(i, members)
	}
	observed.data, observed.parity, observed.shared = s.peakData, s.peakParity, s.peakShared

	// Closing computes the remaining groups with later positions as zeros, then writes closing Media.
	s.resetPeaks()
	for g := members + 1; g <= members+p.K-1; g++ {
		s.compute(g, members)
	}
	observed.closingParity = s.peakParity
	if len(s.data) != 0 {
		t.Fatalf("%d data shards remain after closing computed every group", len(s.data))
	}
	for _, shards := range p.Closing(members) {
		s.register(shards)
	}
	if len(s.parity) != 0 {
		t.Fatalf("%d parity shards remain after the closing Media were written", len(s.parity))
	}
	return observed, s.peakShared
}
