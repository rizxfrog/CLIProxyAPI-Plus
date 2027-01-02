//go:build darwin || linux

package magpie

import (
	"syscall"
	"time"
)

// Includes the in-process loopback server, but not the Bun child.
func init() {
	capacityGoCPU = func() (time.Duration, error) {
		var usage syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
			return 0, err
		}
		return time.Duration(usage.Utime.Nano() + usage.Stime.Nano()), nil
	}
}
