//go:build linux

package browser

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// shmDest is SHM_DEST: the segment is already marked for removal.
const shmDest = 0o1000

// releaseXvfbFramebuffer marks an Xvfb framebuffer segment for removal after
// checking that creatorPid created it. The kernel frees it once the last
// process attached to it (Xvfb, voxl) detaches or exits.
func releaseXvfbFramebuffer(shmid, creatorPid int) error {
	var desc unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(shmid, unix.IPC_STAT, &desc); err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if int(desc.Cpid) != creatorPid {
		return fmt.Errorf("segment was created by pid %d, not Xvfb pid %d", desc.Cpid, creatorPid)
	}
	if desc.Perm.Mode&shmDest != 0 {
		return nil
	}
	if _, err := unix.SysvShmCtl(shmid, unix.IPC_RMID, nil); err != nil {
		return fmt.Errorf("mark for removal: %w", err)
	}
	return nil
}
