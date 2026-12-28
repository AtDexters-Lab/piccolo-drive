//go:build !windows

package small

import (
	"bytes"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// A laptop sleeps while a small copy is being made. This test starts itself once
// more for that, and stops all of it for a while.
func TestSleep(t *testing.T) {
	if os.Getenv("SLEEPS") != "" {
		minute = 100 * time.Millisecond
		b := newBench(t)
		s := b.sit("Raj", t.TempDir())
		s.save("/A.mov", shot(play{Of: "A", Slow: 3}, mb))
		until(t, "work on A", func() bool { return s.q.Status().Part > 0 })
		os.Stdout.WriteString("working\n")
		b.want("Proxy/A.mov", "small A")
		s.rest(1)
		return
	}
	c := exec.Command(os.Args[0], "-test.run", "^TestSleep$")
	c.Env = append(os.Environ(), "SLEEPS=1")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := c.StdoutPipe()
	if err == nil {
		err = c.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	var said []byte
	for b := make([]byte, 1000); !bytes.Contains(said, []byte("working")); {
		n, err := out.Read(b)
		if said = append(said, b[:n]...); err != nil {
			t.Fatalf("%v: %s", err, said)
		}
	}
	syscall.Kill(-c.Process.Pid, syscall.SIGSTOP)
	time.Sleep(3 * time.Second) // twice as long as it may go without getting any further
	syscall.Kill(-c.Process.Pid, syscall.SIGCONT)
	rest := new(bytes.Buffer)
	rest.ReadFrom(out)
	if err := c.Wait(); err != nil {
		t.Errorf("%v: %s%s", err, said, rest)
	}
}
