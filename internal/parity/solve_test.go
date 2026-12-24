package parity

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// combine returns the sum of factor times shard.
func combine(t *testing.T, factors []byte, shards [][]byte, size int) []byte {
	t.Helper()
	sum := make([]byte, size)
	for i, factor := range factors {
		if err := AddScaled(sum, shards[i], factor); err != nil {
			t.Fatal(err)
		}
	}
	return sum
}

func TestSolveAnyKShards(t *testing.T) {
	// Any k shards of a group determine every data shard through their equations alone; k−1 do not.
	random := rand.New(rand.NewPCG(1, 2))
	for _, code := range [][2]int{{1, 1}, {4, 2}, {6, 3}, {8, 3}, {20, 6}} {
		k, m := code[0], code[1]
		coder, err := NewCoder(k, m)
		if err != nil {
			t.Fatal(err)
		}
		const size = 4096
		shards, equations := make([][]byte, k+m), make([][]byte, k+m)
		for i := range shards {
			shards[i], equations[i] = make([]byte, size), make([]byte, k)
			if i < k {
				equations[i][i] = 1
				for j := range shards[i] {
					shards[i][j] = byte(random.Uint32())
				}
				continue
			}
			for q := 1; q <= k; q++ {
				equations[i][q-1] = coder.Coefficient(i-k+1, q)
			}
		}
		if err := coder.Encode(shards[:k], shards[k:]); err != nil {
			t.Fatal(err)
		}
		for range 50 {
			chosen := random.Perm(k + m)[:k]
			known, rows := make([][]byte, k), make([][]byte, k)
			for i, index := range chosen {
				known[i], rows[i] = shards[index], equations[index]
			}
			target := random.IntN(k)
			factors, ok := Solve(rows, target)
			if !ok {
				t.Fatalf("%d+%d: shards %v do not determine data shard %d", k, m, chosen, target)
			}
			if !bytes.Equal(combine(t, factors, known, size), shards[target]) {
				t.Fatalf("%d+%d: shards %v rebuild data shard %d wrongly", k, m, chosen, target)
			}
		}
		if k > 1 {
			missing := make([][]byte, 0, k-1)
			for index := 1; index < k; index++ {
				missing = append(missing, equations[index])
			}
			if _, ok := Solve(missing, 0); ok {
				t.Errorf("%d+%d: %d shards determine one more data shard", k, m, k-1)
			}
		}
	}
}

func TestSolvePrefersEarlierEquations(t *testing.T) {
	// Data shards known as zeros or local come first, so only the shards still needed get a factor, and
	// a parity shard that covers part of the group is enough for the data shards it covers.
	local, parity := []byte{0, 1, 0, 0}, []byte{7, 9, 0, 0}
	factors, ok := Solve([][]byte{local, parity, {1, 1, 1, 1}, {1, 2, 3, 4}}, 0)
	if !ok || !bytes.Equal(factors, []byte{gfMul(9, gfInverse(7)), gfInverse(7), 0, 0}) {
		t.Fatalf("factors %v, determined %t", factors, ok)
	}
	if _, ok := Solve([][]byte{local, parity}, 2); ok {
		t.Fatal("a data shard no equation covers is determined")
	}
	if err := AddScaled(make([]byte, 2), make([]byte, 3), 1); err == nil {
		t.Fatal("a shard longer than the sum is added")
	}
}
