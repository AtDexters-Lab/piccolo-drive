//go:build !windows

package link

import (
	"os"
	"testing"
)

// hold keeps us from reading files, as a virus scanner does in Windows.
func hold(t *testing.T, names ...string) (free func()) {
	t.Helper()
	if len(names) == 0 {
		t.Fatal("there is nothing to hold")
	}
	set := func(mode os.FileMode) {
		for _, x := range names {
			if err := os.Chmod(x, mode); err != nil {
				t.Fatalf("it has gone: %v", err)
			}
		}
	}
	set(0)
	if f, err := os.Open(names[0]); err == nil {
		f.Close()
		t.Skip("root reads everything")
	}
	return func() { set(0o600) }
}
