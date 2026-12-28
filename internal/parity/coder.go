package parity

import (
	"fmt"
	"sync"

	"github.com/klauspost/reedsolomon"
)

// Coder computes the parity shards of groups with k data and m parity shards.
//
// The code is systematic Reed–Solomon over GF(2^8) with the reducing polynomial
// x^8 + x^4 + x^3 + x^2 + 1 (0x11D). Parity index r (1 … m) is the sum over data positions q (1 … k)
// of C[r−1][q−1] × data_q, where C is the Cauchy matrix C[i][j] = 1/((k+i) XOR j). The k+m elements
// k+i and j are distinct, so every square submatrix of C is invertible and any k shards of a group
// recover the others. The matrix is built here and handed to klauspost/reedsolomon, so the on-Media
// format does not depend on that library's default matrix.
type Coder struct {
	k, m   int
	matrix [][]byte // the m parity rows given to enc
	enc    reedsolomon.Encoder
}

// NewCoder returns a Coder for k data and m parity shards.
func NewCoder(k, m int) (*Coder, error) {
	if err := validateCode(k, m); err != nil {
		return nil, err
	}
	matrix := cauchyMatrix(k, m)
	enc, err := reedsolomon.New(k, m, reedsolomon.WithCustomMatrix(matrix))
	if err != nil {
		return nil, fmt.Errorf("create %d+%d reed-solomon coder failed, %w", k, m, err)
	}
	return &Coder{k: k, m: m, matrix: matrix, enc: enc}, nil
}

// Coefficient returns the factor, never 0, with which data position q (1 … k) enters parity index r
// (1 … m). It is recorded with every parity shard, so that recovery needs no matrix formula.
func (c *Coder) Coefficient(r, q int) byte {
	return c.matrix[r-1][q-1]
}

// Encode computes one window of a group's parity. data holds the k data positions in order; each may
// be nil for an absent position or shorter than the window, and bytes beyond its length count as
// zeros. parity holds the m parity indexes, slices of the window's length that Encode overwrites.
func (c *Coder) Encode(data, parity [][]byte) error {
	if len(data) != c.k {
		return fmt.Errorf("encode got %d data shards, want %d", len(data), c.k)
	}
	if err := c.checkParity(parity); err != nil {
		return err
	}

	// Add every data position to zeroed parity.
	for _, p := range parity {
		clear(p)
	}
	for q, d := range data {
		if err := c.add(q, d, parity); err != nil {
			return err
		}
	}
	return nil
}

// checkParity reports whether parity holds m slices of one length.
func (c *Coder) checkParity(parity [][]byte) error {
	if len(parity) != c.m {
		return fmt.Errorf("encode got %d parity shards, want %d", len(parity), c.m)
	}
	for r, p := range parity {
		if len(p) != len(parity[0]) {
			return fmt.Errorf("parity index %d has %d bytes, want %d", r+1, len(p), len(parity[0]))
		}
	}
	return nil
}

// add adds data input q to the m parity slices; data may be shorter than them but not longer.
func (c *Coder) add(q int, data []byte, parity [][]byte) error {
	n := len(data)
	if n == 0 {
		return nil
	}
	if n > len(parity[0]) {
		return fmt.Errorf("data position %d has %d bytes, more than the %d-byte window", q+1, n, len(parity[0]))
	}

	// Zeros beyond a short shard add nothing, so only the parity prefix it covers changes.
	if n < len(parity[0]) {
		prefix := make([][]byte, len(parity))
		for r, p := range parity {
			prefix[r] = p[:n]
		}
		parity = prefix
	}
	if err := c.enc.EncodeIdx(data, q, parity); err != nil {
		return fmt.Errorf("encode data position %d failed, %w", q+1, err)
	}
	return nil
}

// cauchyMatrix returns the m parity rows C[i][j] = 1/((k+i) XOR j) over GF(2^8).
func cauchyMatrix(k, m int) [][]byte {
	rows := make([][]byte, m)
	for i := range rows {
		rows[i] = make([]byte, k)
		for j := range rows[i] {
			rows[i][j] = gfInverse(byte(k+i) ^ byte(j))
		}
	}
	return rows
}

// gfInverse returns the multiplicative inverse of a nonzero element.
func gfInverse(a byte) byte { return gfInverses()[a] }

// gfInverses holds the multiplicative inverse of every nonzero element of GF(2^8); entry 0 is 0.
var gfInverses = sync.OnceValue(func() *[256]byte {
	inv := new([256]byte)
	for a := 1; a < 256; a++ {
		for b := 1; b < 256; b++ {
			if gfMul(byte(a), byte(b)) == 1 {
				inv[a] = byte(b)
				break
			}
		}
	}
	return inv
})

// gfMul multiplies in GF(2^8) modulo x^8 + x^4 + x^3 + x^2 + 1.
func gfMul(a, b byte) byte {
	var p byte
	for ; b > 0; b >>= 1 {
		if b&1 != 0 {
			p ^= a
		}
		carry := a & 0x80
		a <<= 1
		if carry != 0 {
			a ^= 0x1d
		}
	}
	return p
}
