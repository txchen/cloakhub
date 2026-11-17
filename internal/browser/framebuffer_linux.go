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
// process attached to it (Xvfb, voxl, briefly the Hub) detaches or exits.
//
// The caller must hold creatorPid unreaped (procs.Handle.HoldPid) for the whole
// call. Then this cannot remove a segment Xvfb did not create, however ids and
// pids are reused:
//
//  1. Attaching pins the segment S that has id shmid now: an attached segment
//     is never destroyed, so IPC_STAT, the creator check and IPC_RMID all act
//     on S, and the kernel rejects any other segment's id.
//  2. S's creator pid is recorded by the kernel when S is created and never
//     changes. The check requires it to equal creatorPid.
//  3. Suppose S was not created by Xvfb. Xvfb has held creatorPid from its
//     fork until now (it is unreaped), so no other process could create S
//     under that pid in that time. S must then predate Xvfb, created by an
//     earlier holder of that pid number. But Xvfb's own segment had id shmid
//     while S already existed, live ids are unique, and a segment's id never
//     changes, so S cannot have id shmid. Contradiction.
//
// Hence S is Xvfb's, whatever happened to Xvfb's segment and its id meanwhile.
// Children Xvfb forks have their own pids and fail the check.
func releaseXvfbFramebuffer(shmid, creatorPid int) error {
	pin, err := unix.SysvShmAttach(shmid, 0, unix.SHM_RDONLY)
	if err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	defer func() { _ = unix.SysvShmDetach(pin) }()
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
