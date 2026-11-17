//go:build !linux

package procs

// waitExitedWithoutReaping returns at once where waitid(WNOWAIT) is unavailable;
// HoldPid then only orders against reaping without a zombie guarantee.
func waitExitedWithoutReaping(int) {}
