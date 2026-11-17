//go:build linux

package procs

import (
	"errors"

	"golang.org/x/sys/unix"
)

// waitExitedWithoutReaping blocks until pid has exited, leaving it a zombie
// (WNOWAIT) so its pid stays reserved until cmd.Wait reaps it. It reports
// whether the exit was observed.
func waitExitedWithoutReaping(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil
		}
	}
}
