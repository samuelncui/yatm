package parity

// DataShard names one data shard of a member. The zero DataShard marks an absent data position, one
// that would fall before member 1 and counts as zeros.
type DataShard struct {
	// Member is the series number of the member holding the shard.
	Member int
	// Index is the shard's place j (1 … k) in the member's data area, bytes (j−1)S to jS.
	Index int
}

// ParityShard names one parity shard of a series.
type ParityShard struct {
	// Group is the parity group, numbered by the member whose sealing completes it.
	Group int
	// Index is the parity index r (1 … m), the row of the encoding matrix.
	Index int
}

// DataGroup returns the parity group of data shard s and its data position there; position q is
// data input q−1 of Coder.Encode.
func (p Params) DataGroup(s DataShard) (group, position int) {
	return s.Member + s.Index - 1, p.K - s.Index + 1
}

// ShardLength returns the valid length of data shard index (1 … k) in a data area of areaBytes bytes.
func (p Params) ShardLength(areaBytes int64, index int) int64 {
	return min(max(areaBytes-int64(index-1)*p.ShardSize, 0), p.ShardSize)
}

// GroupData returns the data shards of a group in data position order; positions on members before
// 1 are zero DataShards.
func (p Params) GroupData(group int) []DataShard {
	shards := make([]DataShard, p.K)
	for q := 1; q <= p.K; q++ {
		member := group - p.K + q
		if member < 1 {
			continue
		}
		shards[q-1] = DataShard{Member: member, Index: p.K - q + 1}
	}
	return shards
}

// ParityMember returns the member whose parity area carries parity shard s, unless the series closes
// before that member is written.
func (p Params) ParityMember(s ParityShard) int {
	return s.Group + s.Index
}

// MemberParity returns the min(m, member−1) parity shards a member carries, in parity-area order:
// ascending group, so the first parity shard of the group the previous member completed, the one
// computed last, comes last.
func (p Params) MemberParity(member int) []ParityShard {
	n := min(p.M, member-1)
	shards := make([]ParityShard, 0, max(n, 0))
	for r := n; r >= 1; r-- {
		shards = append(shards, ParityShard{Group: member - r, Index: r})
	}
	return shards
}

// Closing returns, for each closing Media r at index r−1, the parity shards it holds when the series
// closes after its last data member, in ascending group.
//
// Closing Media r holds parity index r of every group with data on a member up to last (g ≤
// last+k−1) whose parity r would land on a member after last (g+r > last); data positions on members
// after last count as zeros. It holds k−1+r shards when last ≥ r, so m closing Media hold
// mk + m(m−1)/2 and no two shards of a group share a Media. A series without data members needs none.
func (p Params) Closing(last int) [][]ParityShard {
	if last < 1 {
		return nil
	}

	media := make([][]ParityShard, p.M)
	for r := 1; r <= p.M; r++ {
		for g := max(1, last-r+1); g <= last+p.K-1; g++ {
			media[r-1] = append(media[r-1], ParityShard{Group: g, Index: r})
		}
	}
	return media
}
