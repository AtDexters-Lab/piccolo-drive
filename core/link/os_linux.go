package link

import (
	"os"
	"strings"
)

// runID names this run of the computer. After a restart or a power cut it is
// another one.
func runID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}
