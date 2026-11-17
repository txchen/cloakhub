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
//
// Ownership is established without relying on ids or pids being unlikely to
// repeat; see releaseXvfbFramebuffer for the argument.

// xvfbShmidLine matches Xvfb's "screen 0 shmid 12345" announcement.
var xvfbShmidLine = regexp.MustCompile(`^screen (\d+) shmid (\d+)\s*$`)

// xvfbProcess is the part of *procs.Handle the watcher needs.
type xvfbProcess interface {
	Pid() int
	HoldPid() bool
	ReleasePid()
}

// framebufferWatcher reads Xvfb's stderr from a pipe only that Xvfb (and its
// children) can write, forwards it, and releases each framebuffer segment Xvfb
// announces while holding Xvfb unreaped, so Xvfb's pid names Xvfb alone.
type framebufferWatcher struct {
	out     io.Writer
	release func(shmid, creatorPid int) error
	proc    xvfbProcess

	stderr  io.ReadCloser // nil in tests that feed Write directly
	pending []byte

	screen0     chan struct{} // closed once screen 0's announcement was handled
	screen0Once sync.Once
	drained     chan struct{} // closed when run returns
}

const maxPendingStderr = 64 * 1024

// stderrDrainWait bounds how long reaping Xvfb waits for stderr EOF, which
// normally comes at once; a child keeping the pipe open must not stall it.
// Liveness only: past it, HoldPid still keeps a release and the reap apart.
var stderrDrainWait = 2 * time.Second

// newFramebufferWatcher watches stderr, the read end of Xvfb's stderr pipe. It
// is fixed here because beforeReap may run before started.
func newFramebufferWatcher(out io.Writer, release func(shmid, creatorPid int) error, stderr io.ReadCloser) *framebufferWatcher {
	return &framebufferWatcher{out: out, release: release, stderr: stderr, screen0: make(chan struct{}), drained: make(chan struct{})}
}

// started records the Xvfb process; call it before any output is handled.
func (w *framebufferWatcher) started(proc xvfbProcess) { w.proc = proc }

// run consumes stderr until EOF or until beforeReap closes it.
func (w *framebufferWatcher) run() {
	defer close(w.drained)
	defer w.stderr.Close()
	buf := make([]byte, 4096)
	for {
		n, err := w.stderr.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// beforeReap runs after Xvfb exited, while it is still a zombie: announcements
// already written are handled under a valid pid hold before the pid is freed.
// It returns within stderrDrainWait. If a descendant still holds the pipe
// open, the read end is closed so run (and its fd) cannot outlive the display;
// anything handled after that fails HoldPid and is left in place.
func (w *framebufferWatcher) beforeReap() {
	timer := time.NewTimer(stderrDrainWait)
	defer timer.Stop()
	select {
	case <-w.drained:
	case <-timer.C:
		log.Printf("Xvfb stderr still open %s after exit; closing it", stderrDrainWait)
		_ = w.stderr.Close() // unblocks the Read in run
	}
}

// Write splits output into lines; one goroutine calls it.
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
	if screen == 0 {
		defer w.screen0Once.Do(func() { close(w.screen0) })
	}
	if w.proc == nil {
		return
	}
	pid := w.proc.Pid()
	if !w.proc.HoldPid() {
		// Reaped already, so pid may name another process now: leave the
		// segment rather than risk removing someone else's.
		log.Printf("Xvfb pid %d was reaped before framebuffer shmid %d could be verified; left in place", pid, shmid)
		return
	}
	// Only the non-blocking shm syscalls run under the hold; logging, which can
	// block on the Hub stderr, waits until it is released.
	err := w.release(shmid, pid)
	w.proc.ReleasePid()
	if err != nil {
		log.Printf("Xvfb framebuffer shmid %d (pid %d) not released: %v", shmid, pid, err)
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
		select {
		case <-w.screen0:
			return true
		default:
			return false
		}
	case <-timer.C:
		return false
	}
}
