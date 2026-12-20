//go:build linux || darwin

package localsetup

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session/home"
)

// fakeServiceSocket names, in a copy of this test binary started as
// "sproozi service run", the control socket it serves; fakeEarlierService
// makes it a service from an earlier release.
// heldLock is the lock a serving fake service holds for its lifetime.
var heldLock *os.File

const (
	fakeServiceSocket  = "SPROOZI_TEST_FAKE_SERVICE_SOCKET"
	fakeEarlierService = "SPROOZI_TEST_FAKE_EARLIER_SERVICE"
	// fakeServiceError is what its session listing fails with, or
	// fakeSilent for one that never answers.
	fakeServiceError = "SPROOZI_TEST_FAKE_SERVICE_ERROR"
	fakeSilent       = "silent"
	// fakeSlowSecond makes every copy but the first look for another one late,
	// as on a busy machine.
	fakeSlowSecond = "SPROOZI_TEST_FAKE_SERVICE_SLOW_SECOND"
)

// The test binary doubles as "sproozi service run". The first copy to take
// the lock serves the control socket and names its own process in a session
// listing, as the real service does once it owns the state directory's
// stores. A later copy finds the lock taken and exits once the copy holding
// it has. The real one exits on "another Sproozi service is using directory"
// as soon as the service answers, which can come before the start that
// spawned it polls the socket; StartService then reports that its copy
// exited, which these tests do not cover. A copy exits by itself after 30
// seconds, so a failed test leaves nothing running. A service from an
// earlier release names no process; its "service start" wrote service.pid
// instead.
func init() {
	socket := os.Getenv(fakeServiceSocket)
	if socket == "" {
		return
	}
	reply := home.Response{PID: os.Getpid(), Error: os.Getenv(fakeServiceError), CleanupHeld: os.Getenv(fakeServiceError)}
	if root := os.Getenv(fakeEarlierService); root != "" {
		reply = home.Response{}
		if privatefs.Replace(root, "service.pid", []byte(strconv.Itoa(os.Getpid())+"\n")) != nil {
			os.Exit(1)
		}
	}
	time.AfterFunc(30*time.Second, func() { os.Exit(0) })
	if os.Getenv(fakeSlowSecond) != "" {
		if _, err := os.OpenFile(socket+".first", os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			<-time.After(250 * time.Millisecond) //nolint:sproozilint // the delay is what the test is about
		}
	}
	lock, err := os.OpenFile(socket+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		os.Exit(1)
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) // until the holder exits
		os.Exit(1)
	}
	heldLock = lock // kept open: the lock is released when this copy exits
	// Remove a socket that a stopped copy left; the lock says none serves it.
	_ = os.Remove(socket)
	l, err := net.Listen("unix", socket)
	if err != nil || os.Chmod(socket, 0o600) != nil {
		os.Exit(1)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func() {
			defer func() { _ = c.Close() }()
			_, _ = bufio.NewReader(c).ReadBytes('\n')
			if reply.Error == fakeSilent {
				return
			}
			_ = json.NewEncoder(c).Encode(reply)
		}()
	}
}

// fakeInstallation is a layout and state directory short enough for the
// control socket's path, with this test binary as the service it starts.
func fakeInstallation(t *testing.T) (Layout, home.Config, string) {
	t.Helper()
	root, err := privatefs.TempDir("/tmp", "sz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	state := filepath.Join(root, "s")
	if err = privatefs.EnsureDir(state); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeServiceSocket, home.SocketPath(state))
	return Layout{Root: root}, home.Config{Directory: state}, executable
}

// Two session commands that each find the service stopped both start one;
// the copy that loses exits. Whichever copy serves, "service stop" stops it,
// and the other, however slow it was to start, doesn't take over.
func TestServiceStopStopsTheServiceAfterConcurrentStarts(t *testing.T) {
	for round := range 5 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			l, c, executable := fakeInstallation(t)
			t.Setenv(fakeSlowSecond, "1")
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range 2 {
				wg.Go(func() { _, errs[i] = StartService(t.Context(), l, c, executable, 10*time.Second) })
			}
			wg.Wait()
			if errs[0] != nil || errs[1] != nil {
				t.Fatalf("starts returned %v", errs)
			}
			if _, err := StopService(t.Context(), l, c, false, 5*time.Second); err != nil {
				t.Fatalf("service stop: %v", err)
			}
			if ServiceState(t.Context(), l, c).Running {
				t.Fatal("the service still runs after service stop")
			}
		})
	}
}

// A service.pid naming a live process that is not the service, such as one
// that reused the PID of a copy that exited, is never signalled once the
// service names its own process.
func TestServiceStopNeverSignalsAProcessTheServiceDoesNotName(t *testing.T) {
	l, c, executable := fakeInstallation(t)
	if _, err := StartService(t.Context(), l, c, executable, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = other.Wait(); close(ended) }()
	t.Cleanup(func() { _ = other.Process.Kill(); <-ended })
	if err := privatefs.Replace(l.Root, filepath.Base(l.ServicePID()),
		[]byte(strconv.Itoa(other.Process.Pid)+"\n")); err != nil {
		t.Fatal(err)
	}
	_, stopErr := StopService(t.Context(), l, c, false, 5*time.Second)
	select {
	case <-ended:
		t.Fatalf("service stop signalled process %d, which service.pid named", other.Process.Pid)
	case <-time.After(200 * time.Millisecond):
	}
	if stopErr != nil || ServiceState(t.Context(), l, c).Running {
		t.Fatalf("service stop left the service running: %v", stopErr)
	}
}

// A service from an earlier release names no process, so service stop
// stops the one its "service start" recorded in service.pid.
func TestServiceStopStopsAnEarlierReleasesService(t *testing.T) {
	l, c, executable := fakeInstallation(t)
	t.Setenv(fakeEarlierService, l.Root)
	if _, err := StartService(t.Context(), l, c, executable, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if status := ServiceState(t.Context(), l, c); status.PID <= 0 {
		t.Fatalf("the earlier release's service.pid was not read: %+v", status)
	}
	if _, err := StopService(t.Context(), l, c, false, 5*time.Second); err != nil {
		t.Fatalf("service stop: %v", err)
	}
	if ServiceState(t.Context(), l, c).Running {
		t.Fatal("the service still runs after service stop")
	}
}

// A service that runs but can't list its sessions says why when it is started,
// asked or stopped, and --leave-running stops it: it can't say what is active.
func TestServiceThatCannotListItsSessionsSaysWhyAndStops(t *testing.T) {
	l, c, executable := fakeInstallation(t)
	const cause = "checkpoint exceeds the limit"
	t.Setenv(fakeServiceError, cause)
	for range 2 {
		status, err := StartService(t.Context(), l, c, executable, 10*time.Second)
		if err == nil || !strings.Contains(err.Error(), cause) || !status.Running || status.PID <= 0 {
			t.Fatalf("start: %+v %v", status, err)
		}
	}
	if status := ServiceState(t.Context(), l, c); status.CleanupHeld != cause {
		t.Fatalf("clean-up is held by %q", status.CleanupHeld)
	}
	if _, err := RestartIdle(t.Context(), l, c, executable); err == nil || !strings.Contains(err.Error(), cause) {
		t.Fatalf("restart: %v", err)
	}
	if _, err := StopService(t.Context(), l, c, false, 5*time.Second); err == nil || !strings.Contains(err.Error(), "--leave-running") {
		t.Fatalf("stop: %v", err)
	}
	if status, err := StopService(t.Context(), l, c, true, 5*time.Second); err != nil || status.Running {
		t.Fatalf("stop --leave-running: %+v %v", status, err)
	}
	if status := ServiceState(t.Context(), l, c); status.Running || status.Error != "" {
		t.Fatalf("it still runs: %+v", status)
	}
}

// A process that has the control socket and doesn't answer is no stopped service.
func TestServiceThatDoesNotAnswerIsNotReportedStopped(t *testing.T) {
	l, c, executable := fakeInstallation(t)
	t.Setenv(fakeServiceError, fakeSilent)
	// Five seconds are enough for the fake to take its socket on a busy machine.
	if _, err := StartService(t.Context(), l, c, executable, 5*time.Second); err == nil || !strings.Contains(err.Error(), "did not become ready: ") {
		t.Fatalf("start: %v", err)
	}
	if _, err := StopService(t.Context(), l, c, true, time.Second); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("stop: %v", err)
	}
	if _, err := StartService(t.Context(), l, c, executable, time.Second); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("start again: %v", err)
	}
}
