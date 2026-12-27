// Package parity computes the parity shards of a Media series and the relations between its members.
//
// A Media series protects Media written one after another with chain erasure coding: each parity
// group has k data shards on k consecutive members and m parity shards on the next m members, coded
// with Cauchy Reed–Solomon over GF(2^8). Members are numbered by series number from 1.
//
// A group is numbered by the member whose sealing completes it, the last member holding its data.
// Group g has data position q (1 … k) on member g−k+q, where it is that member's data shard k−q+1,
// and parity index r (1 … m) on member g+r. Member i's data shard j therefore belongs to group
// i+j−1, member i carries parity index r of group i−r, and sealing member i completes exactly group i.
// Data positions on members before 1 are absent and count as zeros.
package parity

import (
	"fmt"

	"github.com/samuelncui/yatm/internal/usertext"
)

// MaxShards is the largest k+m GF(2^8) Reed–Solomon supports.
const MaxShards = 256

// shardAlign is the unit ShardSizeFor rounds down to.
const shardAlign = 1 << 20

// Params are the coding parameters a Media series fixes when it is created.
type Params struct {
	// K is the number of data shards of a parity group, at least 1.
	K int
	// M is the number of parity shards of a parity group, at least 1; K+M is at most MaxShards.
	M int
	// ShardSize is the size S in bytes of every data and parity shard.
	ShardSize int64
}

// Validate reports whether p describes a usable series.
func (p Params) Validate() error {
	if err := validateCode(p.K, p.M); err != nil {
		return err
	}
	if p.ShardSize <= 0 {
		return fmt.Errorf("shard size %d is not positive", p.ShardSize)
	}
	return nil
}

// validateCode reports whether k data and m parity shards form a supported code.
func validateCode(k, m int) error {
	if k < 1 || m < 1 || k+m > MaxShards {
		return usertext.With(fmt.Errorf("parity code %d+%d is invalid: k and m must be at least 1 and k+m at most %d",
			k, m, MaxShards), "The values k and m must be at least 1. Their sum must be at most %d.", MaxShards)
	}
	return nil
}

// ShardSizeFor returns the shard size S of a series with k data and m parity shards on Media of an
// estimated capacity in bytes: capacity/(k+m) rounded down to a whole MiB, so that k+m shards never
// exceed the estimate and every shard boundary is aligned to the 512-byte tar block and to any
// power-of-two Tape block size up to 1 MiB. It returns 0 when the capacity is below k+m MiB.
func ShardSizeFor(capacity int64, k, m int) int64 {
	if k < 1 || m < 1 {
		return 0
	}
	return capacity / int64(k+m) / shardAlign * shardAlign
}
