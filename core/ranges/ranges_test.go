package ranges

import (
	"math/rand"
	"testing"
)

// Checks the range set against a plain list of booleans.
func TestRangesAgainstBits(t *testing.T) {
	const size = 200
	for seed := int64(0); seed < 400; seed++ {
		rnd := rand.New(rand.NewSource(seed))
		var r Ranges
		bits := make([]bool, size)
		for step := 0; step < 60; step++ {
			a := rnd.Int63n(size)
			b := a + rnd.Int63n(size-a+1)
			on := rnd.Intn(3) > 0
			if on {
				r.Add(a, b)
			} else {
				r.Cut(a, b)
			}
			for i := a; i < b; i++ {
				bits[i] = on
			}
			var n int64
			for i, v := range bits {
				if v {
					n++
				}
				run := int64(0)
				for k := i; k < size && bits[k]; k++ {
					run++
				}
				if got := r.From(int64(i)); got != run {
					t.Fatalf("seed %d: From(%d)=%d want %d in %v", seed, i, got, run, r)
				}
			}
			if r.Len() != n {
				t.Fatalf("seed %d: Len=%d want %d", seed, r.Len(), n)
			}
			for i := 1; i < len(r); i++ {
				if r[i][0] <= r[i-1][1] {
					t.Fatalf("seed %d: not merged: %v", seed, r)
				}
			}
			x, y := rnd.Int63n(size), rnd.Int63n(size)
			if x > y {
				x, y = y, x
			}
			if got := r.Within(x, y).Len() + r.Gaps(x, y).Len(); got != y-x {
				t.Fatalf("seed %d: Within+Gaps=%d want %d", seed, got, y-x)
			}
		}
	}
}
