//go:build linux

package browser

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// TestReleaseXvfbFramebufferChecksCreatorAndDefersToDetach uses real kernel
// segments: a wrong creator pid is refused, and a released segment stays usable
// while attached and is gone after the last detach.
func TestReleaseXvfbFramebufferChecksCreatorAndDefersToDetach(t *testing.T) {
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err != nil {
		t.Skipf("System V shared memory unavailable: %v", err)
	}
	t.Cleanup(func() { _, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil) })
	mem, err := unix.SysvShmAttach(id, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	stat := func() (*unix.SysvShmDesc, error) {
		var desc unix.SysvShmDesc
		_, err := unix.SysvShmCtl(id, unix.IPC_STAT, &desc)
		return &desc, err
	}

	if err := releaseXvfbFramebuffer(id, os.Getpid()+1); err == nil {
		t.Error("released a segment created by another pid")
	}
	if desc, _ := stat(); desc.Perm.Mode&shmDest != 0 {
		t.Fatal("foreign segment was marked for removal")
	}

	if err := releaseXvfbFramebuffer(id, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	desc, err := stat()
	if err != nil || desc.Perm.Mode&shmDest == 0 || desc.Nattch != 1 {
		t.Fatalf("after release: %+v %v", desc, err)
	}
	mem[0] = 42 // still usable while attached
	if again, err := unix.SysvShmAttach(id, 0, unix.SHM_RDONLY); err != nil || again[0] != 42 {
		t.Fatalf("marked segment must stay attachable (voxl attaches after Xvfb): %v", err)
	} else {
		unix.SysvShmDetach(again)
	}
	if err := releaseXvfbFramebuffer(id, os.Getpid()); err != nil {
		t.Errorf("second release: %v", err)
	}
	if err := unix.SysvShmDetach(mem); err != nil {
		t.Fatal(err)
	}
	if _, err := stat(); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EIDRM) {
		t.Errorf("segment outlived its last detach: %v", err)
	}
}

// An Xvfb that crashed right after announcing its framebuffer has detached
// (nattch 0); the segment is still its own and must still be freed.
func TestReleaseXvfbFramebufferFreesSegmentOfExitedXvfb(t *testing.T) {
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err != nil {
		t.Skipf("System V shared memory unavailable: %v", err)
	}
	t.Cleanup(func() { _, _ = unix.SysvShmCtl(id, unix.IPC_RMID, nil) })
	if err := releaseXvfbFramebuffer(id, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	var desc unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(id, unix.IPC_STAT, &desc); err == nil {
		t.Errorf("unattached segment survived release: %+v", desc)
	}
}

// A stale id (its segment already gone) must not reach a newer segment, even
// one created by the same pid.
func TestReleaseXvfbFramebufferIgnoresStaleIDs(t *testing.T) {
	old, err := unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err != nil {
		t.Skipf("System V shared memory unavailable: %v", err)
	}
	if _, err := unix.SysvShmCtl(old, unix.IPC_RMID, nil); err != nil {
		t.Fatal(err)
	}
	fresh, err := unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = unix.SysvShmCtl(fresh, unix.IPC_RMID, nil) })
	if fresh == old {
		t.Fatalf("kernel reused id %d immediately", old)
	}
	if err := releaseXvfbFramebuffer(old, os.Getpid()); !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EIDRM) {
		t.Errorf("stale id: %v", err)
	}
	var desc unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(fresh, unix.IPC_STAT, &desc); err != nil || desc.Perm.Mode&shmDest != 0 {
		t.Errorf("newer segment disturbed: %+v %v", desc, err)
	}
}
