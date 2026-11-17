//go:build !linux

package procs

// waitExitedWithoutReaping cannot observe an exit without reaping here; callers
// skip BeforeReap and HoldPid fails from the start.
func waitExitedWithoutReaping(int) bool { return false }
