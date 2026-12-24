package parity

import (
	"bytes"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"testing"
)

// randomBytes returns n reproducible random bytes.
func randomBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return b
}

// newTestCoder returns a Coder or stops the test.
func newTestCoder(t testing.TB, k, m int) *Coder {
	t.Helper()
	coder, err := NewCoder(k, m)
	if err != nil {
		t.Fatalf("NewCoder(%d, %d) failed: %v", k, m, err)
	}
	return coder
}

// encodedShards returns k random data shards of n bytes followed by their m parity shards.
func encodedShards(t testing.TB, coder *Coder, rng *rand.Rand, n int) [][]byte {
	t.Helper()
	shards := make([][]byte, coder.k+coder.m)
	for i := range shards {
		if i < coder.k {
			shards[i] = randomBytes(rng, n)
			continue
		}
		shards[i] = make([]byte, n)
	}
	if err := coder.Encode(shards[:coder.k], shards[coder.k:]); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}
	return shards
}

// checkRecovers drops the shards not in kept and checks that the others give every one.
func checkRecovers(t *testing.T, coder *Coder, shards [][]byte, kept func(i int) bool) {
	t.Helper()
	got := make([][]byte, len(shards))
	for i := range shards {
		if kept(i) {
			got[i] = shards[i]
		}
	}
	if err := coder.enc.Reconstruct(got); err != nil {
		t.Fatalf("Reconstruct failed: %v", err)
	}
	for i := range shards {
		if !bytes.Equal(got[i], shards[i]) {
			t.Fatalf("shard %d differs after reconstruction", i)
		}
	}
}

// refMul is GF(2^8) multiplication by table, built from gfMul.
var refMul = func() (table [256][256]byte) {
	for a := range 256 {
		for b := range 256 {
			table[a][b] = gfMul(byte(a), byte(b))
		}
	}
	return table
}()

// refInverse inverts a nonzero element as a^254, independently of gfInverses.
func refInverse(a byte) byte {
	r := byte(1)
	for range 254 {
		r = refMul[r][a]
	}
	return r
}

// refEncode computes parity straight from the documented matrix C[i][j] = 1/((k+i) XOR j), treating
// short or nil data as zero-padded to n bytes.
func refEncode(k, m, n int, data [][]byte) [][]byte {
	parity := make([][]byte, m)
	for i := range parity {
		parity[i] = make([]byte, n)
		for j, d := range data {
			coef := refInverse(byte(k+i) ^ byte(j))
			for x, v := range d {
				parity[i][x] ^= refMul[coef][v]
			}
		}
	}
	return parity
}

func TestReconstructExhaustive(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 0))
	for k := 1; k <= 8; k++ {
		for m := 1; m <= 4; m++ {
			t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
				coder := newTestCoder(t, k, m)
				shards := encodedShards(t, coder, rng, 97)
				for kept := uint(0); kept < 1<<(k+m); kept++ {
					if bits.OnesCount(kept) != k {
						continue
					}
					checkRecovers(t, coder, shards, func(i int) bool { return kept&(1<<i) != 0 })
				}
			})
		}
	}
}

func TestLargeCodes(t *testing.T) {
	rng := rand.New(rand.NewPCG(2, 0))
	for _, c := range [][2]int{{255, 1}, {1, 255}, {128, 128}, {200, 56}, {32, 224}, {17, 5}} {
		k, m := c[0], c[1]
		t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
			// Any m lost shards are recovered.
			coder := newTestCoder(t, k, m)
			shards := encodedShards(t, coder, rng, 200)
			for range 3 {
				lost := make(map[int]bool, m)
				for _, i := range rng.Perm(k + m)[:m] {
					lost[i] = true
				}
				checkRecovers(t, coder, shards, func(i int) bool { return !lost[i] })
			}

			// One shard fewer than k is not enough.
			got := make([][]byte, k+m)
			for _, i := range rng.Perm(k + m)[:k-1] {
				got[i] = shards[i]
			}
			if err := coder.enc.Reconstruct(got); err == nil {
				t.Fatalf("Reconstruct from %d shards succeeded", k-1)
			}
		})
	}

	// Codes outside k ≥ 1, m ≥ 1 and k+m ≤ 256 are rejected.
	for _, c := range [][2]int{{0, 1}, {1, 0}, {-1, 2}, {200, 57}, {1, 256}, {256, 1}} {
		if _, err := NewCoder(c[0], c[1]); err == nil {
			t.Errorf("NewCoder(%d, %d) succeeded", c[0], c[1])
		}
		if err := (Params{K: c[0], M: c[1], ShardSize: 1 << 20}).Validate(); err == nil {
			t.Errorf("Params %d+%d validated", c[0], c[1])
		}
	}
	if err := (Params{K: 4, M: 2}).Validate(); err == nil {
		t.Error("Params without a shard size validated")
	}
	if err := (Params{K: 255, M: 1, ShardSize: 1}).Validate(); err != nil {
		t.Errorf("Params 255+1 failed: %v", err)
	}
}

func TestEncodeShortAndAbsentShards(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 0))
	const window = 1000
	for _, c := range [][2]int{{6, 3}, {4, 2}, {1, 1}, {8, 3}} {
		k, m := c[0], c[1]
		t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
			coder := newTestCoder(t, k, m)

			// Mix absent, empty, short and full positions.
			lengths := []int{-1, 10, window, 0, window - 1, -1, 1, 513}
			data := make([][]byte, k)
			padded := make([][]byte, k)
			for q := range data {
				padded[q] = make([]byte, window)
				if l := lengths[q%len(lengths)]; l >= 0 {
					data[q] = randomBytes(rng, l)
					copy(padded[q], data[q])
				}
			}

			// Encode the short form and the zero-padded form over dirty parity buffers.
			got := make([][]byte, m)
			want := make([][]byte, m)
			for r := range got {
				got[r] = randomBytes(rng, window)
				want[r] = randomBytes(rng, window)
			}
			if err := coder.Encode(data, got); err != nil {
				t.Fatalf("Encode short shards failed: %v", err)
			}
			if err := coder.Encode(padded, want); err != nil {
				t.Fatalf("Encode padded shards failed: %v", err)
			}
			for r := range got {
				if !bytes.Equal(got[r], want[r]) {
					t.Fatalf("parity index %d differs from the zero-padded encoding", r+1)
				}
			}

			// A data shard longer than the window is rejected.
			data[0] = make([]byte, window+1)
			if err := coder.Encode(data, got); err == nil {
				t.Fatal("Encode accepted a data shard longer than the window")
			}
		})
	}
}

// TestEncodeMatchesMatrix checks the coder against a direct evaluation of the documented matrix, with
// shards long enough to reach the library's vectorized paths.
func TestEncodeMatchesMatrix(t *testing.T) {
	rng := rand.New(rand.NewPCG(4, 0))
	for _, c := range [][3]int{{4, 2, 1 << 20}, {6, 2, 333}, {6, 3, 1<<20 + 37}, {8, 3, 4096}, {12, 4, 70000}} {
		k, m, n := c[0], c[1], c[2]
		t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
			coder := newTestCoder(t, k, m)
			data := make([][]byte, k)
			for q := range data {
				data[q] = randomBytes(rng, n-q)
			}
			got := make([][]byte, m)
			for r := range got {
				got[r] = make([]byte, n)
			}
			if err := coder.Encode(data, got); err != nil {
				t.Fatalf("Encode failed: %v", err)
			}
			for r, want := range refEncode(k, m, n, data) {
				if !bytes.Equal(got[r], want) {
					t.Fatalf("parity index %d differs from the documented matrix", r+1)
				}
			}
		})
	}
}

// TestEncodeGolden pins the on-Media parity format: a library upgrade must not change these bytes.
func TestEncodeGolden(t *testing.T) {
	cases := []struct {
		k, m int
		want []string
	}{
		{4, 2, []string{"29bedbe64e883889", "8175f81f30e1ff21"}},
		{8, 3, []string{"85a71e4b3aa34c08", "6d97e0feca7d0ee0", "420545d186c975cf"}},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%d+%d", c.k, c.m), func(t *testing.T) {
			coder := newTestCoder(t, c.k, c.m)
			data := make([][]byte, c.k)
			for q := range data {
				data[q] = make([]byte, 8)
				for x := range data[q] {
					data[q][x] = byte(37*(q*8+x) + 11)
				}
			}
			parity := make([][]byte, c.m)
			for r := range parity {
				parity[r] = make([]byte, 8)
			}
			if err := coder.Encode(data, parity); err != nil {
				t.Fatalf("Encode failed: %v", err)
			}
			for r, want := range c.want {
				if got := fmt.Sprintf("%x", parity[r]); got != want {
					t.Errorf("parity index %d is %s, want %s", r+1, got, want)
				}
			}
		})
	}
}

func FuzzReconstruct(f *testing.F) {
	f.Add(uint8(3), uint8(1), uint16(100), uint64(0b11), uint64(1))
	f.Add(uint8(5), uint8(2), uint16(0), uint64(0b100100001), uint64(2))
	f.Add(uint8(0), uint8(0), uint16(4095), uint64(1), uint64(3))
	f.Fuzz(func(t *testing.T, kSeed, mSeed uint8, length uint16, lost, seed uint64) {
		k, m, n := 1+int(kSeed)%12, 1+int(mSeed)%6, 1+int(length)%4096
		coder := newTestCoder(t, k, m)
		rng := rand.New(rand.NewPCG(seed, 0))

		// Encode data positions of random valid lengths, some absent.
		data := make([][]byte, k)
		for q := range data {
			if rng.IntN(4) > 0 {
				data[q] = randomBytes(rng, rng.IntN(n+1))
			}
		}
		parity := make([][]byte, m)
		for r := range parity {
			parity[r] = make([]byte, n)
		}
		if err := coder.Encode(data, parity); err != nil {
			t.Fatalf("Encode failed: %v", err)
		}

		// Supply known zeros beyond each valid length and lose up to m shards picked by lost.
		shards := make([][]byte, 0, k+m)
		for _, d := range data {
			shards = append(shards, append(d[:len(d):len(d)], make([]byte, n-len(d))...))
		}
		shards = append(shards, parity...)
		dropped := make(map[int]bool, m)
		for i := range k + m {
			if lost&(1<<i) != 0 && len(dropped) < m {
				dropped[i] = true
			}
		}
		checkRecovers(t, coder, shards, func(i int) bool { return !dropped[i] })
	})
}

// benchmarkWindow is a disk turn of the default settings.
const benchmarkWindow = 64 << 20

// BenchmarkEncode measures Encode on 64 MiB windows, the production window. Run it with -cpu 1 for
// per-core throughput: the library may split large windows across goroutines.
func BenchmarkEncode(b *testing.B) {
	rng := rand.New(rand.NewPCG(5, 0))
	shard := randomBytes(rng, benchmarkWindow)
	for _, c := range [][2]int{{4, 2}, {6, 2}, {6, 3}, {8, 3}} {
		k, m := c[0], c[1]
		b.Run(fmt.Sprintf("%d+%d", k, m), func(b *testing.B) {
			coder := newTestCoder(b, k, m)

			// Every position reads the same window, as EncodeGroup refills one buffer.
			data := make([][]byte, k)
			for q := range data {
				data[q] = shard
			}
			parity := make([][]byte, m)
			for r := range parity {
				parity[r] = make([]byte, benchmarkWindow)
			}
			b.SetBytes(int64(k) * benchmarkWindow)
			for b.Loop() {
				if err := coder.Encode(data, parity); err != nil {
					b.Fatalf("Encode failed: %v", err)
				}
			}
		})
	}
}
