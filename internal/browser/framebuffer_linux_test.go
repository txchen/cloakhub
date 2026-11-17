//go:build linux

package browser

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/txchen/cloakhub/internal/procs"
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

// TestXvfbCrashHelper is a stand-in Xvfb that allocates a real framebuffer
// segment, announces it and exits at once, as an Xvfb crashing during startup.
func TestXvfbCrashHelper(t *testing.T) {
	if os.Getenv("CLOAKHUB_XVFB_CRASH_HELPER") != "1" {
		return
	}
	id, err := unix.SysvShmGet(unix.IPC_PRIVATE, 4096, unix.IPC_CREAT|0o600)
	if err != nil {
		os.Exit(3)
	}
	if _, err := unix.SysvShmAttach(id, 0, 0); err != nil {
		os.Exit(4)
	}
	fmt.Fprintf(os.Stderr, "screen 0 shmid %d\n", id)
	os.Exit(1)
}

func procState(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "gone"
	}
	text := string(raw)
	return strings.Fields(text[strings.LastIndex(text, ")")+1:])[0]
}

// An Xvfb that announces its framebuffer and dies at once is released while it
// is still an unreaped zombie, so its pid cannot have been handed to anyone else.
func TestCrashedXvfbFramebufferIsReleasedBeforeItsPidIsFreed(t *testing.T) {
	// The runtime rebuilds the child environment from os.Environ.
	t.Setenv("CLOAKHUB_XVFB_CRASH_HELPER", "1")
	// Make the release outlast the stderr drain wait, so only the pid hold
	// stands between it and reaping.
	saved := stderrDrainWait
	stderrDrainWait = 20 * time.Millisecond
	t.Cleanup(func() { stderrDrainWait = saved })
	dataRoot := t.TempDir()
	owned := procs.NewRegistry(dataRoot)
	owned.Wait = func(time.Duration) {}
	var mu sync.Mutex
	var shmid, xvfbPid int
	var states []string
	releasedDone := make(chan struct{}, 1)
	runtime := &VoxlDisplayRuntime{
		XvfbBin: "/usr/bin/Xvfb", VoxlBin: "/usr/local/bin/voxl", Owned: owned, XRoot: dataRoot,
		Command: func(name string, args ...string) *exec.Cmd {
			if name == "/usr/bin/Xvfb" {
				return exec.Command(os.Args[0], "-test.run=^TestXvfbCrashHelper$")
			}
			return helperProcess(t, "sleep")(name, args...)
		},
		ReleaseFramebuffer: func(id, pid int) error {
			// Linger: the helper exits right after announcing, so without the
			// pid hold it would be reaped (and its pid free) by the time we look.
			time.Sleep(300 * time.Millisecond)
			mu.Lock()
			shmid, xvfbPid = id, pid
			states = append(states, procState(pid))
			mu.Unlock()
			defer func() { releasedDone <- struct{}{} }()
			return releaseXvfbFramebuffer(id, pid)
		},
	}
	// The display fails to come up (no X socket); release must still happen.
	if _, err := runtime.Start(DisplayCommand{DisplayNumber: 102, ProfileID: "crash", ScreenWidth: 800, ScreenHeight: 600, ViewerPort: 5902}); err == nil {
		t.Fatal("crashed display started")
	}
	select {
	case <-releasedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("framebuffer announcement never handled")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) != 1 || states[0] != "Z" {
		t.Fatalf("release ran with the Xvfb process in state %v, want an unreaped zombie", states)
	}
	if raw, _ := os.ReadFile(filepath.Join(dataRoot, "runtime", "crash", "display.pid")); strings.TrimSpace(string(raw)) != fmt.Sprint(xvfbPid) {
		t.Errorf("released for pid %d, display.pid says %q", xvfbPid, raw)
	}
	var desc unix.SysvShmDesc
	if _, err := unix.SysvShmCtl(shmid, unix.IPC_STAT, &desc); err == nil {
		unix.SysvShmCtl(shmid, unix.IPC_RMID, nil)
		t.Fatalf("crashed Xvfb's framebuffer %d survived: %+v", shmid, desc)
	}
}
