package films

import (
	"encoding/binary"
	"io"
	"math"
	"time"
)

// enough is how much a film may need a second, in bits, and still go without a small
// copy: that would hardly be smaller.
const enough = 12e6

// Light reports whether a film needs no small copy, because it is small already.
func Light(size int64, length time.Duration) bool {
	return float64(size)*8 <= enough*length.Seconds()
}

// Length reads in a QuickTime or MP4 file how long the film is, without our program. It is
// 0 if that is not known.
func Length(f io.ReaderAt, size int64) time.Duration {
	b := Part(f, size, "moov", "mvhd")
	at := 12 // after its version, and when it was made and changed
	if len(b) > 0 && b[0] == 1 {
		at = 20
	}
	if len(b) < at+8 {
		return 0
	}
	ticks, all := binary.BigEndian.Uint32(b[at:]), uint64(binary.BigEndian.Uint32(b[at+4:]))
	if all == math.MaxUint32 { // it does not know itself
		all = 0
	}
	if b[0] == 1 && len(b) >= at+12 {
		all = binary.BigEndian.Uint64(b[at+4:])
	}
	if s := float64(all) / float64(ticks); ticks > 0 && s < 1e6 {
		return time.Duration(s * float64(time.Second))
	}
	return 0
}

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
