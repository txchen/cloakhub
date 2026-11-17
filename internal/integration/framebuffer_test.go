package integration

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/txchen/cloakhub/internal/browser"
	"github.com/txchen/cloakhub/internal/procs"
	"github.com/txchen/cloakhub/internal/profile"
)

// shmSegment is one row of /proc/sysvipc/shm.
type shmSegment struct {
	shmid, perms, cpid, nattch int
	rss                        int64
}

func sysvSegments(t *testing.T) map[int]shmSegment {
	t.Helper()
	raw, err := os.ReadFile("/proc/sysvipc/shm")
	if err != nil {
		t.Fatal(err)
	}
	segments := map[int]shmSegment{}
	for _, line := range strings.Split(string(raw), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 15 {
			continue
		}
		shmid, _ := strconv.Atoi(f[1])
		perms, _ := strconv.ParseInt(f[2], 8, 32)
		cpid, _ := strconv.Atoi(f[4])
		nattch, _ := strconv.Atoi(f[6])
		rss, _ := strconv.ParseInt(f[14], 10, 64)
		segments[shmid] = shmSegment{shmid: shmid, perms: int(perms), cpid: cpid, nattch: nattch, rss: rss}
	}
	return segments
}

func totals(segments map[int]shmSegment) (int, int64) {
	var rss int64
	for _, s := range segments {
		rss += s.rss
	}
	return len(segments), rss
}

func (f *fixture) displayPid(profileID string) int {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dataRoot, "runtime", profileID, "display.pid"))
	if err != nil {
		f.t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

// framebuffer waits for the -shmem segment Xvfb pid created to satisfy ok.
func framebuffer(t *testing.T, xvfbPid int, ok func(shmSegment) bool) shmSegment {
	t.Helper()
	var last shmSegment
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range sysvSegments(t) {
			if s.cpid == xvfbPid {
				last = s
				if ok(s) {
					return s
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Xvfb %d framebuffer never reached the expected state; last %+v", xvfbPid, last)
	return last
}

func waitGone(t *testing.T, shmid int, why string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := sysvSegments(t)[shmid]; !ok {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("framebuffer shmid %d still present after %s: %+v", shmid, why, sysvSegments(t)[shmid])
}

const shmDest = 0o1000

func directCapture(s shmSegment) bool { return s.perms&shmDest != 0 && s.nattch >= 2 }

func openViewer(t *testing.T, f *fixture, profileID string) *websocket.Conn {
	t.Helper()
	if _, err := f.runtime.OpenManualViewer(profileID); err != nil {
		t.Fatal(err)
	}
	url := "ws" + strings.TrimPrefix(f.server.URL, "http") + "/ui/profiles/" + profileID + "/display/ws"
	var conn *websocket.Conn
	var err error
	for range 50 {
		if conn, _, err = websocket.DefaultDialer.Dial(url, nil); err == nil {
			return conn
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("viewer %s: %v", profileID, err)
	return nil
}

// viewerStreams reads until the viewer delivers a binary (video) message.
func viewerStreams(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		kind, _, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("viewer stream: %v", err)
		}
		if kind == websocket.BinaryMessage {
			return
		}
	}
}

func screenshot(t *testing.T, cdpPort int, html string) {
	t.Helper()
	page := openPage(t, cdpPort, "data:text/html,"+html)
	defer page.close()
	data, _ := page.call("Page.captureScreenshot", map[string]any{"format": "png"})["data"].(string)
	if len(data) < 1000 {
		t.Errorf("screenshot of %d bytes", len(data))
	}
}

// TestXvfbFramebufferIsFreedOnEveryExit is the regression test for Xvfb -shmem
// segments outliving their display: each headed start used to leave its whole
// framebuffer in kernel memory after stop, crash or failed start.
func TestXvfbFramebufferIsFreedOnEveryExit(t *testing.T) {
	f := newFixture(t, true)
	baseCount, baseRSS := totals(sysvSegments(t))

	f.create(`{"profile_id":"neighbour"}`)
	f.create(`{"profile_id":"cycled"}`)
	f.create(`{"profile_id":"crashed"}`)

	neighbour, err := f.runtime.Start("neighbour")
	if err != nil {
		t.Fatal(err)
	}
	viewer := openViewer(t, f, "neighbour")
	defer viewer.Close()
	viewerStreams(t, viewer)
	// Marked for removal, yet voxl still captures from it directly.
	kept := framebuffer(t, f.displayPid("neighbour"), directCapture)

	// Normal stop, repeated.
	for i := range 3 {
		state, err := f.runtime.Start("cycled")
		if err != nil {
			t.Fatal(err)
		}
		conn := openViewer(t, f, "cycled")
		viewerStreams(t, conn)
		fb := framebuffer(t, f.displayPid("cycled"), directCapture)
		screenshot(t, state.CdpPort, "<h1>cycle "+strconv.Itoa(i)+"</h1>")
		if _, err := f.runtime.Stop("cycled", profile.StopManual); err != nil {
			t.Fatal(err)
		}
		conn.Close()
		waitGone(t, fb.shmid, "normal stop")
	}

	// Forced termination: SIGKILL the display and browser process groups.
	if _, err := f.runtime.Start("crashed"); err != nil {
		t.Fatal(err)
	}
	crashedConn := openViewer(t, f, "crashed")
	viewerStreams(t, crashedConn)
	xvfbPid := f.displayPid("crashed")
	fb := framebuffer(t, xvfbPid, directCapture)
	raw, _ := os.ReadFile(filepath.Join(f.dataRoot, "runtime", "crashed", "streamer.pid"))
	voxlPid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	raw, _ = os.ReadFile(filepath.Join(f.dataRoot, "runtime", "crashed", "browser.pid"))
	browserPid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	for _, pid := range []int{browserPid, voxlPid, xvfbPid} {
		procs.SignalGroup(pid, syscall.SIGKILL)
	}
	crashedConn.Close()
	waitGone(t, fb.shmid, "SIGKILL")
	f.runtime.Stop("crashed", profile.StopManual)

	// Failed start: Xvfb comes up, voxl cannot start, the display is torn down.
	failing := &browser.VoxlDisplayRuntime{XvfbBin: f.bins.Xvfb, VoxlBin: "/nonexistent/voxl", Owned: procs.NewRegistry(f.dataRoot)}
	if _, err := failing.Start(browser.DisplayCommand{DisplayNumber: 250, ProfileID: "failing", ScreenWidth: 1280, ScreenHeight: 720, ViewerPort: 1}); err == nil {
		t.Fatal("display started without voxl")
	}

	// The neighbour, its framebuffer and its viewer were unaffected throughout.
	if s, ok := sysvSegments(t)[kept.shmid]; !ok || !directCapture(s) {
		t.Fatalf("running neighbour's framebuffer disturbed: %+v %v", s, ok)
	}
	viewerStreams(t, viewer)
	screenshot(t, neighbour.CdpPort, "<h1>neighbour</h1>")

	if _, err := f.runtime.Stop("neighbour", profile.StopManual); err != nil {
		t.Fatal(err)
	}
	waitGone(t, kept.shmid, "neighbour stop")
	deadline := time.Now().Add(10 * time.Second)
	for {
		count, rss := totals(sysvSegments(t))
		if count == baseCount && rss == baseRSS {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("System V shared memory not back to baseline: %d segments/%d bytes, baseline %d/%d: %+v", count, rss, baseCount, baseRSS, sysvSegments(t))
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Every exit path above reaped its processes.
	if zombies := zombieChildren(); len(zombies) != 0 {
		t.Errorf("unreaped children left: %v", zombies)
	}
}

func zombieChildren() []string {
	entries, _ := os.ReadDir("/proc")
	var zombies []string
	for _, entry := range entries {
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/status")
		if err != nil {
			continue
		}
		status := string(raw)
		if strings.Contains(status, "\nState:\tZ") && strings.Contains(status, "\nPPid:\t"+strconv.Itoa(os.Getpid())+"\n") {
			zombies = append(zombies, entry.Name())
		}
	}
	return zombies
}
