package browser

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/txchen/cloakhub/internal/procs"
)

func TestFramebufferWatcherReleasesAnnouncedSegments(t *testing.T) {
	var out bytes.Buffer
	type call struct{ shmid, pid int }
	var calls []call
	proc := &fakeXvfb{pid: 321}
	w := newFramebufferWatcher(&out, func(shmid, pid int) error {
		if !proc.held {
			t.Error("released without holding the Xvfb pid")
		}
		calls = append(calls, call{shmid, pid})
		return nil
	}, nil)
	w.started(proc)
	// Chunks split mid-line, unrelated output and a lookalike must not confuse it.
	for _, chunk := range []string{"_XSERVTransmkdir: Owner of /tmp/.X11-unix should be set to root\nscr", "een 0 shm", "id 98307\nnot screen 1 shmid 5\n", "screen 1 shmid 7\n"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("write %d %v", n, err)
		}
	}
	if fmt.Sprint(calls) != "[{98307 321} {7 321}]" {
		t.Errorf("released %v", calls)
	}
	if !strings.Contains(out.String(), "screen 0 shmid 98307\n") || !strings.Contains(out.String(), "_XSERVTrans") {
		t.Errorf("stderr not forwarded: %q", out.String())
	}
	select {
	case <-w.screen0:
	default:
		t.Error("screen 0 not reported")
	}
}

// fakeXvfb stands in for a procs.Handle.
type fakeXvfb struct {
	pid          int
	reaped, held bool
}

func (f *fakeXvfb) Pid() int { return f.pid }
func (f *fakeXvfb) HoldPid() bool {
	if f.reaped {
		return false
	}
	f.held = true
	return true
}
func (f *fakeXvfb) ReleasePid() { f.held = false }

func TestFramebufferWatcherSkipsReleaseWithoutHeldPid(t *testing.T) {
	released := false
	w := newFramebufferWatcher(nil, func(int, int) error { released = true; return nil }, nil)
	w.Write([]byte("screen 0 shmid 1\n"))
	// Once Xvfb is reaped its pid may belong to another process.
	w.started(&fakeXvfb{pid: 9, reaped: true})
	w.Write([]byte("screen 0 shmid 2\n"))
	if released {
		t.Error("released a segment without holding the Xvfb pid")
	}
	select {
	case <-w.screen0:
	default:
		t.Error("startup must not wait for an announcement that was skipped")
	}
}

func TestDisplayRuntimeReleasesXvfbFramebufferAnnouncedOnStderr(t *testing.T) {
	dataRoot := t.TempDir()
	owned := procs.NewRegistry(dataRoot)
	owned.Wait = func(time.Duration) {}
	var mu sync.Mutex
	released := map[int]int{}
	runtime := &VoxlDisplayRuntime{
		XvfbBin: "/usr/bin/Xvfb", VoxlBin: "/usr/local/bin/voxl", Owned: owned, XRoot: dataRoot,
		Command: func(name string, args ...string) *exec.Cmd {
			mode := "sleep"
			if name == "/usr/bin/Xvfb" {
				mode = "xvfb"
			}
			return helperProcess(t, mode)(name, args...)
		},
		WaitForDisplay: func(int, *procs.Handle) error { return nil },
		ReleaseFramebuffer: func(shmid, pid int) error {
			mu.Lock()
			released[shmid] = pid
			mu.Unlock()
			return nil
		},
	}
	handle, err := runtime.Start(DisplayCommand{DisplayNumber: 101, ProfileID: "fb", ScreenWidth: 800, ScreenHeight: 600, ViewerPort: 5901})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { handle.Kill(); <-handle.Done() }()
	raw, _ := os.ReadFile(filepath.Join(dataRoot, "runtime", "fb", "display.pid"))
	xvfbPid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		pid, ok := released[helperShmid]
		mu.Unlock()
		if ok {
			if pid != xvfbPid || xvfbPid == 0 {
				t.Errorf("released for pid %d, Xvfb is %d", pid, xvfbPid)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("framebuffer announced on Xvfb stderr was not released")
}
