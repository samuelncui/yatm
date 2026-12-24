package parity

import (
	"fmt"
	"math/bits"
	"testing"
)

// smallCodes lists every code with k ≤ 6 and m ≤ 4.
func smallCodes() []Params {
	var codes []Params
	for k := 1; k <= 6; k++ {
		for m := 1; m <= 4; m++ {
			codes = append(codes, Params{K: k, M: m})
		}
	}
	return codes
}

// name returns a subtest name for p's code.
func name(p Params) string {
	return fmt.Sprintf("%d+%d", p.K, p.M)
}

func TestLayout(t *testing.T) {
	const members = 30
	for _, p := range smallCodes() {
		t.Run(name(p), func(t *testing.T) {
			k, m := p.K, p.M

			// Member i's data shard j belongs to group i+j−1 at position k−j+1, and back.
			for i := 1; i <= members; i++ {
				for j := 1; j <= k; j++ {
					s := DataShard{Member: i, Index: j}
					g, q := p.DataGroup(s)
					if g != i+j-1 || q != k-j+1 {
						t.Fatalf("DataGroup(%v) = %d, %d, want %d, %d", s, g, q, i+j-1, k-j+1)
					}
					if got := p.GroupData(g)[q-1]; got != s {
						t.Fatalf("GroupData(%d)[%d] = %v, want %v", g, q-1, got, s)
					}
				}
			}

			// Group g has data position q on member g−k+q, absent before member 1, and the latest
			// one is member g, so sealing member g completes it.
			for g := 1; g <= members; g++ {
				data := p.GroupData(g)
				if len(data) != k || data[k-1].Member != g {
					t.Fatalf("GroupData(%d) = %v, want k shards ending on member %d", g, data, g)
				}
				for q, s := range data {
					member := g - k + q + 1
					if member < 1 && s != (DataShard{}) || member >= 1 && s.Member != member {
						t.Fatalf("GroupData(%d)[%d] = %v, want member %d", g, q, s, member)
					}
				}
			}

			// Member i carries min(m, i−1) parity shards, parity r of group i−r, in ascending group;
			// together members carry every shard whose member exists, each once.
			carried := map[ParityShard]int{}
			for i := 1; i <= members; i++ {
				shards := p.MemberParity(i)
				if len(shards) != min(m, i-1) {
					t.Fatalf("member %d carries %d parity shards, want %d", i, len(shards), min(m, i-1))
				}
				for n, s := range shards {
					if s.Group+s.Index != i || p.ParityMember(s) != i || s.Index < 1 || s.Index > m {
						t.Fatalf("member %d carries %v", i, s)
					}
					if n > 0 && s.Group <= shards[n-1].Group {
						t.Fatalf("member %d parity area is not in ascending group: %v", i, shards)
					}
					carried[s]++
				}
			}
			for g := 1; g <= members; g++ {
				for r := 1; r <= m; r++ {
					s := ParityShard{Group: g, Index: r}
					want := 0
					if g+r <= members {
						want = 1
					}
					if carried[s] != want {
						t.Fatalf("%v is carried %d times, want %d", s, carried[s], want)
					}
					if p.ParityMember(s) <= g {
						t.Fatalf("%v lands on member %d, which holds the group's data", s, p.ParityMember(s))
					}
				}
			}
		})
	}
}

func TestClosing(t *testing.T) {
	for _, p := range smallCodes() {
		t.Run(name(p), func(t *testing.T) {
			k, m := p.K, p.M
			if p.Closing(0) != nil {
				t.Fatal("a series without data members needs closing Media")
			}
			for last := 1; last <= k+m+3; last++ {
				media := p.Closing(last)
				if len(media) != m {
					t.Fatalf("last %d: %d closing Media, want %d", last, len(media), m)
				}

				// Closing Media r holds parity index r of k−1+r distinct groups (fewer in a series
				// shorter than r), m closing Media mk + m(m−1)/2.
				total := 0
				placed := map[ParityShard]int{}
				for r, shards := range media {
					want := k - 1 + r + 1
					if last < r+1 {
						want = last + k - 1
					}
					if len(shards) != want {
						t.Fatalf("last %d: closing Media %d holds %d shards, want %d", last, r+1, len(shards), want)
					}
					groups := map[int]bool{}
					for _, s := range shards {
						if s.Index != r+1 || groups[s.Group] {
							t.Fatalf("last %d: closing Media %d holds %v twice or out of index", last, r+1, s)
						}
						groups[s.Group] = true
						placed[s]++
					}
					total += len(shards)
				}
				if last >= m && total != m*k+m*(m-1)/2 {
					t.Fatalf("last %d: closing Media hold %d shards, want %d", last, total, m*k+m*(m-1)/2)
				}

				// With the members' parity areas, every group with data on a member up to last has all
				// m parity shards exactly once, and no other group has any.
				for i := 1; i <= last; i++ {
					for _, s := range p.MemberParity(i) {
						placed[s]++
					}
				}
				for g := 1; g <= last+k+m; g++ {
					hasData := false
					for _, s := range p.GroupData(g) {
						hasData = hasData || s.Member >= 1 && s.Member <= last
					}
					for r := 1; r <= m; r++ {
						s := ParityShard{Group: g, Index: r}
						if hasData && placed[s] != 1 || !hasData && placed[s] != 0 {
							t.Fatalf("last %d: %v is placed %d times", last, s, placed[s])
						}
					}
				}
			}
		})
	}
}

// minRecoveryLoad returns the fewest other members to load so that each of member's k groups has at
// least k known shards: absent data positions, data on loaded members, and parity on loaded members.
func minRecoveryLoad(p Params, member int) int {
	// Collect the members holding a shard of member's groups.
	var groups []int
	index := map[int]int{}
	var candidates []int
	for j := 1; j <= p.K; j++ {
		g, _ := p.DataGroup(DataShard{Member: member, Index: j})
		groups = append(groups, g)
		holders := []int{}
		for _, s := range p.GroupData(g) {
			holders = append(holders, s.Member)
		}
		for r := 1; r <= p.M; r++ {
			holders = append(holders, p.ParityMember(ParityShard{Group: g, Index: r}))
		}
		for _, h := range holders {
			if _, ok := index[h]; !ok && h >= 1 && h != member {
				index[h] = len(candidates)
				candidates = append(candidates, h)
			}
		}
	}

	// Try every set of candidates.
	best := len(candidates)
	for set := uint(0); set < 1<<len(candidates); set++ {
		if bits.OnesCount(set) >= best {
			continue
		}
		loaded := func(h int) bool { i, ok := index[h]; return ok && set&(1<<i) != 0 }
		enough := true
		for _, g := range groups {
			known := 0
			for _, s := range p.GroupData(g) {
				if s.Member < 1 || loaded(s.Member) {
					known++
				}
			}
			for r := 1; r <= p.M; r++ {
				if loaded(p.ParityMember(ParityShard{Group: g, Index: r})) {
					known++
				}
			}
			enough = enough && known >= p.K
		}
		if enough {
			best = bits.OnesCount(set)
		}
	}
	return best
}

func TestWholeMemberRecovery(t *testing.T) {
	for _, c := range []struct {
		p    Params
		want int
	}{
		{Params{K: 4, M: 2}, 6},
		{Params{K: 6, M: 2}, 10},
		{Params{K: 8, M: 3}, 13},
	} {
		t.Run(name(c.p), func(t *testing.T) {
			// Member 50 is far from the series start, so no absent position helps.
			if got := minRecoveryLoad(c.p, 50); got != c.want || got != 2*c.p.K-c.p.M {
				t.Fatalf("recovering a member loads %d members, want %d", got, c.want)
			}
		})
	}
}
