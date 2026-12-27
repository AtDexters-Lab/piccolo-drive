package wire

import (
	"fmt"
	"strings"
	"testing"
)

func TestSeen(t *testing.T) {
	list := Both("ua-2,f123", Mine("b"))
	for ver, want := range map[string]bool{"ua-2": true, "ua": false, "ua-3": false, "f123": true, "f12": false, "ub": true, "ub-7": true, "uc": false, "": false} {
		if Seen(list, ver) != want {
			t.Errorf("Seen(%q, %q) is %v", list, ver, !want)
		}
	}
	if Seen("", "") || Seen("*", "") || Seen("*", "f1") {
		t.Error("nothing counts as something")
	}
	if got := Both("a,b", "b,,c"); got != "a,b,c" {
		t.Errorf("together they are %q", got)
	}
	for i := range 1000 {
		list = Both(list, fmt.Sprint(i))
	}
	if n := strings.Count(list, ","); n != 199 || !Seen(list, "999") {
		t.Errorf("it names %d", n+1)
	}
}
