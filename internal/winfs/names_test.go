package winfs

import "testing"

func TestNames(t *testing.T) {
	for name, want := range map[string]string{
		"take 2.mov": "take 2.mov", "16:9 cut?.mov": "16：9 cut？.mov", "Folder.": "Folder．", "Folder ": "Folder␠",
		`a\b|c`: "a＼b｜c", ".": ".", "..": "..", "tab\there": "tab␉here", ".hidden": ".hidden", "...": "..．",
	} {
		got := shown(name)
		if got != want {
			t.Errorf("%q is shown as %q, not %q", name, got, want)
		}
		if back := original(got); back != name {
			t.Errorf("%q comes back as %q", name, back)
		}
	}
	if got := shownPath("/a:b/c?/d"); got != "/a：b/c？/d" {
		t.Errorf("path: %q", got)
	}
}
