package browser

import (
	"bytes"
	"io"
	"log"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/txchen/cloakhub/internal/procs"
)

// Xvfb -shmem framebuffer lifetime
//
// With -shmem, Xvfb keeps each screen in an IPC_PRIVATE System V segment and
// announces it on stderr as "screen <n> shmid <id>". voxl finds that segment
// through /proc/sysvipc/shm (by creator pid) and attaches it read-only. On exit,
// even a clean one, Xvfb only detaches it, and voxl never removes a segment it
// did not create. Unless someone marks it for removal, every display leaves its
// whole framebuffer behind in kernel memory.
//
// So the Hub marks it for removal (IPC_RMID) as soon as Xvfb announces it. Linux
// keeps a marked segment alive, listed and attachable while anything is attached,
// so voxl still captures from it directly. The kernel frees it once Xvfb and
// voxl have both detached, whether they stopped, were killed or crashed and
// whether or not the Hub is still running.

// xvfbShmidLine matches Xvfb's "screen 0 shmid 12345" announcement.
var xvfbShmidLine = regexp.MustCompile(`^screen (\d+) shmid (\d+)\s*$`)

// framebufferWatcher forwards Xvfb's stderr and releases each framebuffer
// segment Xvfb announces. The id comes from that Xvfb's own stderr pipe, and
// release checks that the segment's creator pid is that Xvfb's pid, so a reused
// pid or segment id never makes the Hub remove memory it does not own.
type framebufferWatcher struct {
	out     io.Writer
	release func(shmid, creatorPid int) error

	ready chan struct{} // closed once pid is known (or start failed)
	pid   int

	pending []byte

	screen0     chan struct{} // closed once screen 0's segment was handled
	screen0Once sync.Once
}

const maxPendingStderr = 64 * 1024

func newFramebufferWatcher(out io.Writer, release func(shmid, creatorPid int) error) *framebufferWatcher {
	return &framebufferWatcher{out: out, release: release, ready: make(chan struct{}), screen0: make(chan struct{})}
}

// started records the Xvfb pid; 0 means the process never started.
func (w *framebufferWatcher) started(pid int) {
	w.pid = pid
	close(w.ready)
}

// Write is called by os/exec's single stderr copying goroutine.
func (w *framebufferWatcher) Write(p []byte) (int, error) {
	if w.out != nil {
		_, _ = w.out.Write(p)
	}
	w.pending = append(w.pending, p...)
	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			break
		}
		w.line(string(w.pending[:i]))
		w.pending = w.pending[i+1:]
	}
	if len(w.pending) > maxPendingStderr {
		w.pending = w.pending[len(w.pending)-maxPendingStderr:]
	}
	return len(p), nil
}

func (w *framebufferWatcher) line(text string) {
	match := xvfbShmidLine.FindStringSubmatch(text)
	if match == nil {
		return
	}
	screen, err1 := strconv.Atoi(match[1])
	shmid, err2 := strconv.Atoi(match[2])
	if err1 != nil || err2 != nil {
		return
	}
	<-w.ready
	if w.pid > 0 {
		if err := w.release(shmid, w.pid); err != nil {
			log.Printf("Xvfb framebuffer shmid %d (pid %d) not released: %v", shmid, w.pid, err)
		}
	}
	if screen == 0 {
		w.screen0Once.Do(func() { close(w.screen0) })
	}
}

// waitScreen0 waits until screen 0's segment was handled, Xvfb exited or the
// deadline passed. It reports whether the segment was handled.
func (w *framebufferWatcher) waitScreen0(xvfb *procs.Handle, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.screen0:
		return true
	case <-xvfb.Done():
		return false
	case <-timer.C:
		return false
	}
}
