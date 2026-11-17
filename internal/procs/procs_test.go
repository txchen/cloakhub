package procs

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestEnvMarksOwnership(t *testing.T) {
	env := (&Registry{DataRoot: "/data"}).Env("work", []string{"PATH=/bin", "CLOAKHUB_PROFILE_ID=stale"})
	if !slices.Equal(env, []string{"PATH=/bin", "CLOAKHUB_DATA_ROOT=/data", "CLOAKHUB_PROFILE_ID=work"}) {
		t.Errorf("env %v", env)
	}
	if !HasMarker("PATH=/bin\x00CLOAKHUB_DATA_ROOT=/data\x00CLOAKHUB_PROFILE_ID=work", "/data", "work") ||
		HasMarker("CLOAKHUB_DATA_ROOT=/data\x00CLOAKHUB_PROFILE_ID=other", "/data", "work") {
		t.Error("marker matching")
	}
}

func TestCleanupStopsMarkedProcessesAndIgnoresReusedPids(t *testing.T) {
	dataRoot := t.TempDir()
	registry := NewRegistry(dataRoot)
	registry.Wait = func(time.Duration) {}

	owned := exec.Command("sleep", "30")
	owned.Env = registry.Env("work", nil)
	ownedHandle, err := Start(owned)
	if err != nil {
		t.Fatal(err)
	}
	registry.WritePid("work", Display, ownedHandle.Pid())

	bystander := exec.Command("sleep", "30")
	bystanderHandle, err := Start(bystander)
	if err != nil {
		t.Fatal(err)
	}
	defer bystanderHandle.Kill()
	// Pid files from another PID namespace can name unrelated processes, or the Hub.
	registry.WritePid("stale", Display, bystanderHandle.Pid())
	registry.WritePid("hub", Browser, os.Getpid())
	waitForMarker(t, ownedHandle.Pid(), dataRoot, "work")

	if ids := registry.OwnedProfileIDs(nil); !slices.Contains(ids, "work") {
		t.Errorf("owned ids %v", ids)
	}
	registry.Cleanup(nil, nil)
	select {
	case <-ownedHandle.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("owned process survived cleanup")
	}
	if bystanderHandle.Exited() {
		t.Error("cleanup killed a process without the ownership marker")
	}
	if _, err := os.Stat(filepath.Join(dataRoot, "runtime", "work")); !os.IsNotExist(err) {
		t.Error("runtime directory kept")
	}
}

func TestResourceUsageSumsProcessGroups(t *testing.T) {
	dataRoot := t.TempDir()
	registry := NewRegistry(dataRoot)
	cmd := exec.Command("sh", "-c", "sleep 30 & sleep 30")
	cmd.Env = registry.Env("work", nil)
	handle, err := Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Kill()
	registry.WritePid("work", Browser, handle.Pid())
	waitForMarker(t, handle.Pid(), dataRoot, "work")
	time.Sleep(100 * time.Millisecond)
	usage := registry.ResourceUsageByProfile([]string{"work", "idle"})
	if usage["work"].OwnedProcessCount < 2 || usage["work"].RSSBytes == nil || *usage["work"].RSSBytes <= 0 {
		t.Errorf("usage %+v", usage["work"])
	}
	if usage["idle"].OwnedProcessCount != 0 || usage["idle"].RSSBytes != nil {
		t.Errorf("idle usage %+v", usage["idle"])
	}
	handle.Terminate()
	select {
	case <-handle.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("process group survived SIGTERM")
	}
	if code := handle.ExitCode(); code != -1 {
		t.Logf("exit code %d", code)
	}
	_ = syscall.Kill(-handle.Pid(), syscall.SIGKILL)
}

// waitForMarker waits until exec has published the process environment:
// Start returns once the kernel closes the close-on-exec pipe, slightly before
// /proc/<pid>/environ shows the new program's environment. Cleanup targets
// processes from earlier runs, so it never meets this window in the Hub.
func waitForMarker(t *testing.T, pid int, dataRoot, profileID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !HasMarker(environ(pid), dataRoot, profileID) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d never showed its ownership marker", pid)
		}
		time.Sleep(time.Millisecond)
	}
}

func processState(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "gone"
	}
	text := string(raw)
	return strings.Fields(text[strings.LastIndex(text, ")")+1:])[0]
}

// An exited process stays an unreaped zombie, its pid reserved, while
// BeforeReap runs and while any HoldPid is outstanding.
func TestHoldPidKeepsExitedProcessUnreaped(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs waitid(WNOWAIT)")
	}
	gate := make(chan struct{})
	entered := make(chan struct{})
	handle, err := StartWithOptions(exec.Command("true"), StartOptions{BeforeReap: func() {
		close(entered)
		<-gate
	}})
	if err != nil {
		t.Fatal(err)
	}
	pid := handle.Pid()
	<-entered
	if state := processState(pid); state != "Z" {
		t.Fatalf("before reap: state %s, want zombie", state)
	}
	if !handle.HoldPid() {
		t.Fatal("hold refused before reaping")
	}
	close(gate)
	time.Sleep(200 * time.Millisecond)
	if state := processState(pid); state != "Z" || handle.Exited() {
		t.Fatalf("reaped while held: state %s exited %v", state, handle.Exited())
	}
	handle.ReleasePid()
	select {
	case <-handle.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not reaped after release")
	}
	if handle.HoldPid() {
		t.Error("hold granted after reaping")
	}
	if state := processState(pid); state == "Z" {
		t.Error("still a zombie after Done")
	}
}

// waitid cannot watch a process that is not our child: the fail-safe branch.
func TestWaitExitedWithoutReapingRejectsNonChildren(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	done := make(chan bool, 1)
	go func() { done <- waitExitedWithoutReaping(1) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("reported an exit for pid 1")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on a non-child")
	}
}

// Many processes exiting while holds come and go: no deadlock, every process
// reaped, no zombie left, and no hold ever granted after reaping began.
func TestHoldPidUnderConcurrencyReapsEverything(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs waitid(WNOWAIT)")
	}
	const n = 40
	handles := make([]*Handle, n)
	for i := range handles {
		h, err := StartWithOptions(exec.Command("sh", "-c", "sleep 0.0$((RANDOM % 9))"), StartOptions{BeforeReap: func() { time.Sleep(time.Millisecond) }})
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	stop := make(chan struct{})
	var violations, holds int64
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, h := range handles {
		for range 3 {
			wg.Add(1)
			go func(h *Handle) {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if h.HoldPid() {
						state := processState(h.Pid())
						mu.Lock()
						holds++
						if state == "gone" {
							violations++
						}
						mu.Unlock()
						time.Sleep(100 * time.Microsecond)
						h.ReleasePid()
					} else if h.HoldPid() {
						t.Error("hold granted after a refusal")
						h.ReleasePid()
					}
				}
			}(h)
		}
	}
	deadline := time.After(20 * time.Second)
	for _, h := range handles {
		select {
		case <-h.Done():
		case <-deadline:
			t.Fatal("not reaped: deadlock or stall")
		}
	}
	close(stop)
	wg.Wait()
	if violations != 0 {
		t.Errorf("%d of %d holds saw a reaped process", violations, holds)
	}
	if holds == 0 {
		t.Error("no holds exercised")
	}
	for _, h := range handles {
		if state := processState(h.Pid()); state == "Z" {
			t.Errorf("pid %d left a zombie", h.Pid())
		}
	}
}
