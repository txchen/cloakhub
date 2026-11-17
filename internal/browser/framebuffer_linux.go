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
// Why this cannot remove another process's segment:
//   - shmid comes from that Xvfb's private stderr pipe, not from a pid lookup,
//     so a reused Xvfb pid alone names nothing. (os/exec reaps the process
//     before it drains stderr, so the pid may already be free here.)
//   - The kernel checks the full id, slot plus sequence number, on every call;
//     a destroyed segment's id fails with EINVAL and is not handed out again
//     until that slot's sequence wraps (about 2^16 reuses of the slot).
//   - Attaching first pins the segment: an attached segment is never
//     destroyed, so IPC_STAT, the creator check and IPC_RMID below all act on
//     the same segment. Without the pin a destroy and reallocation between
//     IPC_STAT and IPC_RMID could slip in.
//   - The creator must be creatorPid. Pinning a stranger would need both the
//     exact id and the Xvfb pid to be reused within this call.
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
