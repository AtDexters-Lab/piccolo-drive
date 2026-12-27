//go:build windows

package win

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestShortcut makes many at once, beside other work. What Windows prepares for
// them counts for one thread, and Go may go on in another one at any moment.
func TestShortcut(t *testing.T) {
	dir := t.TempDir()
	var all sync.WaitGroup
	for i := range 16 {
		all.Go(func() {
			for n := range 40 {
				p := filepath.Join(dir, fmt.Sprintf("%d %d", i, n))
				if err := os.WriteFile(p, make([]byte, 1<<16), 0o600); err != nil {
					t.Error(err)
				}
				if err := Shortcut(p+".lnk", p, "", "A test"); err != nil {
					t.Errorf("%d %d: %v", i, n, err)
				}
			}
		})
	}
	all.Wait()
}
