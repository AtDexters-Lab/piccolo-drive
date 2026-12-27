// Package ranges keeps track of which parts of a file are there.
package ranges

import "sort"

// Ranges is a set of byte ranges, kept sorted and merged.
type Ranges [][2]int64

// Add puts [a,b) into the set.
func (r *Ranges) Add(a, b int64) {
	if b <= a {
		return
	}
	s := *r
	i := sort.Search(len(s), func(i int) bool { return s[i][1] >= a })
	j := i
	for j < len(s) && s[j][0] <= b {
		a, b = min(a, s[j][0]), max(b, s[j][1])
		j++
	}
	out := make(Ranges, 0, len(s)-(j-i)+1)
	out = append(out, s[:i]...)
	out = append(out, [2]int64{a, b})
	*r = append(out, s[j:]...)
}

// Cut removes [a,b) from the set.
func (r *Ranges) Cut(a, b int64) {
	if b <= a {
		return
	}
	out := make(Ranges, 0, len(*r)+1)
	for _, x := range *r {
		if x[1] <= a || x[0] >= b {
			out = append(out, x)
			continue
		}
		if x[0] < a {
			out = append(out, [2]int64{x[0], a})
		}
		if x[1] > b {
			out = append(out, [2]int64{b, x[1]})
		}
	}
	*r = out
}

// From says how many bytes are present without a gap, starting at off.
func (r Ranges) From(off int64) int64 {
	i := sort.Search(len(r), func(i int) bool { return r[i][1] > off })
	if i < len(r) && r[i][0] <= off {
		return r[i][1] - off
	}
	return 0
}

// Next returns the start of the first range at or after off, or -1.
func (r Ranges) Next(off int64) int64 {
	i := sort.Search(len(r), func(i int) bool { return r[i][1] > off })
	if i == len(r) {
		return -1
	}
	return max(off, r[i][0])
}

// Within returns the parts of the set inside [a,b).
func (r Ranges) Within(a, b int64) Ranges {
	var out Ranges
	i := sort.Search(len(r), func(i int) bool { return r[i][1] > a })
	for ; i < len(r) && r[i][0] < b; i++ {
		out = append(out, [2]int64{max(a, r[i][0]), min(b, r[i][1])})
	}
	return out
}

// Gaps returns the parts of [a,b) that are not in the set.
func (r Ranges) Gaps(a, b int64) Ranges {
	var out Ranges
	at := a
	for _, x := range r.Within(a, b) {
		if x[0] > at {
			out = append(out, [2]int64{at, x[0]})
		}
		at = x[1]
	}
	if at < b {
		out = append(out, [2]int64{at, b})
	}
	return out
}

// Len is the number of bytes in the set.
func (r Ranges) Len() int64 {
	var n int64
	for _, x := range r {
		n += x[1] - x[0]
	}
	return n
}
