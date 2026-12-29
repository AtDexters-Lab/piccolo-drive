package films

import (
	"encoding/binary"
	"io"
)

// mostParts is how many parts of a file are looked at. Real films have a few dozen on
// the way to what we want, and the box reads files that anybody can have put there.
const mostParts = 500

// Part returns a part of a QuickTime or MP4 file, or nothing. Such a file
// consists of parts with a length and a name, and some of them of parts again.
// names say the way to the one that is wanted.
func Part(f io.ReaderAt, size int64, names ...string) []byte {
	from, to := int64(0), size
	for n := 0; from < to && n < mostParts; n++ {
		var h [16]byte
		if k, _ := f.ReadAt(h[:min(16, to-from)], from); k < 8 {
			return nil
		}
		head, long := int64(8), int64(binary.BigEndian.Uint32(h[:]))
		switch long {
		case 0:
			long = to - from
		case 1:
			head, long = 16, int64(binary.BigEndian.Uint64(h[8:]))
		}
		if long < head || long > to-from {
			return nil
		}
		if string(h[4:8]) != names[0] {
			from += long
			continue
		}
		if from, to, names = from+head, from+long, names[1:]; len(names) == 0 {
			b := make([]byte, min(to-from, 1<<20))
			k, _ := f.ReadAt(b, from)
			return b[:k]
		}
	}
	return nil
}
