package winfs

import "strings"

// Other systems allow characters in names that Windows does not, and people
// use them: "16:9 cut?.mov". Such a name is shown with characters that look
// the same, so the file can be opened here too.
var (
	odd = map[rune]rune{'"': '＂', '*': '＊', ':': '：', '<': '＜', '>': '＞', '?': '？', '\\': '＼', '|': '｜'}
	own = func() map[rune]rune {
		m := map[rune]rune{'．': '.', '␠': ' '}
		for a, b := range odd {
			m[b] = a
		}
		for r := rune(1); r < ' '; r++ {
			m[0x2400+r] = r
		}
		return m
	}()
	lookalikes = func() (s string) {
		for r := range own {
			s += string(r)
		}
		return
	}()
)

// shown is how a name appears in Windows.
func shown(name string) string {
	plain := !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
	for _, r := range name {
		if _, is := odd[r]; is || r < ' ' {
			plain = false
		}
	}
	if plain || name == "." || name == ".." {
		return name
	}
	r := []rune(name)
	for i := range r {
		if x, is := odd[r[i]]; is {
			r[i] = x
		} else if r[i] < ' ' {
			r[i] += 0x2400
		}
	}
	switch last := len(r) - 1; r[last] { // Windows drops these at the end
	case '.':
		r[last] = '．'
	case ' ':
		r[last] = '␠'
	}
	return string(r)
}

// shownPath does the same with every part of a path.
func shownPath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		if parts[i] != "" {
			parts[i] = shown(parts[i])
		}
	}
	return strings.Join(parts, "/")
}

// original is the name on the disk of something that shown gave its name.
func original(name string) string {
	return strings.Map(func(r rune) rune {
		if x, is := own[r]; is {
			return x
		}
		return r
	}, name)
}
