package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The disk has come loose, or is not mounted yet when the box starts. What
// people save must not go into the empty folder in its place.
func TestDiskIsNotThere(t *testing.T) {
	program := filepath.Join(t.TempDir(), "piccolo-share")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", program, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b := &box{t: t, dir: filepath.Join(t.TempDir(), "disk"), state: filepath.Join(t.TempDir(), "state.json")}
	b.start(program)
	key := b.key
	b.stop()
	if err := os.Rename(b.dir, b.dir+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(program, "-plain", "-dir", b.dir, "-state", b.state, "-listen", "127.0.0.1:0").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Is it mounted?") {
		t.Fatalf("it says %q (%v)", out, err)
	}
	if left, _ := os.ReadDir(b.dir); len(left) > 0 {
		t.Fatalf("it has put %v there", left)
	}
	if err := os.Remove(b.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(b.dir+".away", b.dir); err != nil {
		t.Fatal(err)
	}
	b.start(program)
	defer b.stop()
	if b.key != key {
		t.Fatal("the link is another one now")
	}
}
