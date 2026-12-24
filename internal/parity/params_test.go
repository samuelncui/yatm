package parity

import "testing"

func TestShardSizeFor(t *testing.T) {
	const mib = 1 << 20
	for _, c := range []struct {
		capacity int64
		k, m     int
		want     int64
	}{
		{1_500_000_000_000, 4, 2, 238_418 * mib},
		{6*mib + mib - 1, 4, 2, mib},
		{6*mib - 1, 4, 2, 0},
		{12_000_000_000_000, 8, 3, 1_040_371 * mib},
		{mib, 0, 2, 0},
	} {
		got := ShardSizeFor(c.capacity, c.k, c.m)
		if got != c.want {
			t.Errorf("ShardSizeFor(%d, %d, %d) = %d, want %d", c.capacity, c.k, c.m, got, c.want)
		}
		if got > 0 && got*int64(c.k+c.m) > c.capacity {
			t.Errorf("ShardSizeFor(%d, %d, %d) = %d overfills the Media", c.capacity, c.k, c.m, got)
		}
	}
}
