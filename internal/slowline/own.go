package slowline

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const own = "PICCOLO_OWN_NETWORK"

// Own runs a test once more, in a network that only it has, where the
// addresses of Air work. In there it returns true. more are shell commands for
// that network.
func Own(t *testing.T, more ...string) bool {
	if os.Getenv(own) != "" {
		return true
	}
	c := exec.Command("unshare", "-rn", "sh", "-c", strings.Join(append(append([]string{"ip link set lo up", "ip route add local 198.18.0.0/15 dev lo"}, more...),
		"echo ready", `exec "$0" -test.run="$1" -test.v`), " && "), os.Args[0], "^"+t.Name()+"$")
	c.Env = append(os.Environ(), own+"=1")
	out, err := c.CombinedOutput()
	if s, ok := strings.CutPrefix(string(out), "ready"); !ok {
		t.Skipf("this computer does not let us have a network of our own: %v %s", err, out)
	} else if err != nil {
		t.Fatalf("%v\n%s", err, s)
	} else {
		t.Log(s)
	}
	return false
}

// OwnAll does it for all tests of a program, and returns true when they still
// have to run.
func OwnAll() bool {
	if os.Getenv(own) != "" {
		return true
	}
	c := exec.Command("unshare", append([]string{"-rn", "sh", "-c", `ip link set lo up && ip route add local 198.18.0.0/15 dev lo && exec "$0" "$@"`}, os.Args...)...)
	c.Env = append(os.Environ(), own+"=1")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		os.Exit(1)
	}
	return false
}
