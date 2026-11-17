//go:build linux

package browser

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/txchen/cloakhub/internal/procs"
)

// zombieChildren lists unreaped children of this test process.
func zombieChildren(t *testing.T) []int {
	t.Helper()
	entries, _ := os.ReadDir("/proc")
	var zombies []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/status")
		if err != nil {
			continue
		}
		status := string(raw)
		if strings.Contains(status, "\nState:\tZ") && strings.Contains(status, fmt.Sprintf("\nPPid:\t%d\n", os.Getpid())) {
			zombies = append(zombies, pid)
		}
	}
	return zombies
}

// TestXvfbLingerHelper is a stand-in Xvfb whose escaped descendant keeps its
// stderr open after it exits.
func TestXvfbLingerHelper(t *testing.T) {
	if os.Getenv("CLOAKHUB_XVFB_LINGER_HELPER") != "1" {
		return
	}
	child := exec.Command("sleep", "30")
	child.Stderr = os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	fmt.Fprintf(os.Stderr, "lingering %d\nscreen 0 shmid %d\n", child.Process.Pid, helperShmid)
	os.Exit(0)
}

// A descendant holding the stderr pipe must not keep Xvfb a zombie, nor keep
// the stderr reader (goroutine and fd) alive, beyond the drain wait.
func TestLingeringStderrDoesNotStallReapingOrLeakReader(t *testing.T) {
	t.Setenv("CLOAKHUB_XVFB_LINGER_HELPER", "1")
	saved := stderrDrainWait
	stderrDrainWait = 200 * time.Millisecond
	t.Cleanup(func() { stderrDrainWait = saved })
	dataRoot := t.TempDir()
	owned := procs.NewRegistry(dataRoot)
	owned.Wait = func(time.Duration) {}
	var mu sync.Mutex
	var states []string
	runtime := &VoxlDisplayRuntime{
		XvfbBin: "/usr/bin/Xvfb", VoxlBin: "/usr/local/bin/voxl", Owned: owned, XRoot: dataRoot,
		Command: func(name string, args ...string) *exec.Cmd {
			if name == "/usr/bin/Xvfb" {
				return exec.Command(os.Args[0], "-test.run=^TestXvfbLingerHelper$")
			}
			return helperProcess(t, "sleep")(name, args...)
		},
		WaitForDisplay: func(int, *procs.Handle) error { return nil },
		ReleaseFramebuffer: func(shmid, pid int) error {
			mu.Lock()
			states = append(states, procState(pid))
			mu.Unlock()
			return nil
		},
	}
	started := time.Now()
	handle, err := runtime.Start(DisplayCommand{DisplayNumber: 103, ProfileID: "linger", ScreenWidth: 800, ScreenHeight: 600, ViewerPort: 5903})
	if err != nil {
		t.Fatal(err)
	}
	display := handle.(*displayHandle).display
	defer func() { handle.Kill(); <-handle.Done() }()
	select {
	case <-display.xvfb.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Xvfb not reaped while a descendant holds its stderr")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("reaping took %s", elapsed)
	}
	select {
	case <-display.framebuffer.drained:
	case <-time.After(2 * time.Second):
		t.Error("stderr reader outlived the drain wait")
	}
	if zombies := zombieChildren(t); len(zombies) != 0 {
		t.Errorf("zombies left: %v", zombies)
	}
	mu.Lock()
	if len(states) != 1 || (states[0] != "Z" && states[0] != "R" && states[0] != "S") {
		t.Errorf("announcement handled with Xvfb in state %v, want unreaped", states)
	}
	mu.Unlock()
	// Stop the escaped descendant; it is not ours to reap (init adopts it).
	for _, pid := range descendantsNamed("sleep", "30") {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

func descendantsNamed(name, arg string) []int {
	entries, _ := os.ReadDir("/proc")
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, _ := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		env, _ := os.ReadFile("/proc/" + entry.Name() + "/environ")
		if len(args) == 2 && args[0] == name && args[1] == arg && strings.Contains(string(env), "CLOAKHUB_XVFB_LINGER_HELPER=1") {
			pids = append(pids, pid)
		}
	}
	return pids
}
