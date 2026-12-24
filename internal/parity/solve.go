package parity

import (
	"fmt"

	"github.com/klauspost/reedsolomon"
)

// Solve finds how known shards combine to one data shard of a parity group. Each equation is what one
// known shard holds as coefficients of the group's unknown data shards: a parity shard's recorded
// coefficients, or a single 1 for a data shard itself. It returns one factor per equation, so that the
// sum of factor times known shard is the data shard at target; a factor of 0 needs no shard. It returns
// false when the equations do not determine that data shard.
//
// It assumes nothing about where the coefficients come from, so parity shards of any linear code over
// this field can take part. Equations are used in order: a later one gets a factor only when the
// earlier ones do not suffice.
func Solve(equations [][]byte, target int) ([]byte, bool) {
	// Reduce the equations one after another, remembering how each reduced row combines the originals.
	type row struct {
		pivot        int
		coefficients []byte
		factors      []byte
	}
	var rows []row
	eliminate := func(coefficients, factors []byte) {
		for _, r := range rows {
			if c := coefficients[r.pivot]; c != 0 {
				addScaled(coefficients, r.coefficients, c)
				addScaled(factors, r.factors, c)
			}
		}
	}
	for i, equation := range equations {
		coefficients, factors := append([]byte(nil), equation...), make([]byte, len(equations))
		factors[i] = 1
		eliminate(coefficients, factors)
		pivot := firstNonzero(coefficients)
		if pivot < 0 {
			continue
		}
		inverse := gfInverse(coefficients[pivot])
		scale(coefficients, inverse)
		scale(factors, inverse)
		rows = append(rows, row{pivot: pivot, coefficients: coefficients, factors: factors})

		// The target is determined as soon as its unit vector reduces to nothing.
		unit, combined := make([]byte, len(equation)), make([]byte, len(equations))
		unit[target] = 1
		eliminate(unit, combined)
		if firstNonzero(unit) < 0 {
			return combined, true
		}
	}
	return nil, false
}

// AddScaled adds factor times data to sum over GF(2^8), byte by byte; data may be shorter than sum, and
// bytes beyond it count as zeros.
func AddScaled(sum, data []byte, factor byte) error {
	if len(data) > len(sum) {
		return fmt.Errorf("add %d bytes of a shard to a sum of %d bytes", len(data), len(sum))
	}
	if factor != 0 {
		new(reedsolomon.LowLevel).GalMulSliceXor(factor, data, sum[:len(data)])
	}
	return nil
}

func addScaled(sum, data []byte, factor byte) {
	for i, d := range data {
		sum[i] ^= gfMul(d, factor)
	}
}

func scale(data []byte, factor byte) {
	for i, d := range data {
		data[i] = gfMul(d, factor)
	}
}

func firstNonzero(data []byte) int {
	for i, d := range data {
		if d != 0 {
			return i
		}
	}
	return -1
}
