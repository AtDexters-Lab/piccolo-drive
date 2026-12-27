package link

import "golang.org/x/sys/unix"

// runID names this run of the computer. After a restart or a power cut it is
// another one. So far this has only been built, not run.
func runID() string {
	s, _ := unix.Sysctl("kern.bootsessionuuid")
	return s
}
