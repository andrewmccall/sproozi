package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"golang.org/x/sys/unix"
)

// startNative runs script as the harness under a terminal supervisor.
func startNative(t *testing.T, script string, deadline time.Time) *nativepty.Supervisor {
	t.Helper()
	native, err := nativepty.Start(nativepty.Launch{Executable: "/bin/sh", Args: []string{"-c", script},
		Env: []string{testPathEnvironment, testTerminalEnvironment}, Dir: testutil.PrivateDir(t), Deadline: deadline,
		Size: nativepty.Size{Rows: 24, Columns: 80}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = native.Stop(ctx)
	})
	awaitReady(t, native, script)
	return native
}

// awaitReady waits until script, if it says when it is ready, has made Ctrl+C a
// key, as Codex does: one sent sooner would end its shell.
func awaitReady(t *testing.T, native *nativepty.Supervisor, script string) {
	t.Helper()
	if strings.Contains(script, "echo ready") &&
		!testutil.Eventually(10*time.Second, func() bool { return len(native.Tail(1)) != 0 }) {
		t.Fatal("the stand-in harness did not start")
	}
}

// watching runs watch, native's exit watcher, and ends both with the test: the
// watcher's exit report reads the harnesses' homes, which the next test sets.
func watching(t *testing.T, native *nativepty.Supervisor, watch func()) {
	t.Helper()
	finished := make(chan struct{})
	go func() {
		watch()
		close(finished)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = native.Stop(ctx)
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("the exit watcher did not finish")
		}
	})
}

// watched is an active supervisor whose exit watcher runs, as activate
// leaves it. configure changes it before the watcher starts, which reads it.
func watched(t *testing.T, native *nativepty.Supervisor, configure ...func(*server)) *server {
	t.Helper()
	s := &server{native: native, life: lifecycle{phase: phaseActive}, threadID: selected, done: make(chan struct{}),
		config: config{Harness: harness.NativeCodex, ThreadID: selected}, reports: &bytes.Buffer{}}
	for _, set := range configure {
		set(s)
	}
	watching(t, native, func() { s.watch(native, func() {}) })
	return s
}

// ended runs drive, waits for the supervisor to finish and returns the exit
// reports it wrote, which it writes before it finishes.
func ended(t *testing.T, s *server, drive func()) []harness.NativeExitReport {
	t.Helper()
	drive()
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not finish")
	}
	var reports []harness.NativeExitReport
	for line := range strings.SplitSeq(s.reports.(*bytes.Buffer).String(), "\n") {
		if r, ok := harness.ParseNativeExitReport([]byte(line)); ok {
			reports = append(reports, r)
		}
	}
	return reports
}

func TestSelfExitIsReportedOnce(t *testing.T) {
	native := startNative(t, "exit 3", time.Now().Add(time.Minute))
	s := watched(t, native)
	reports := ended(t, s, func() {})
	if len(reports) != 1 || reports[0].Cause != harness.NativeExitSelf || reports[0].Code != 3 {
		t.Fatalf("self exit reports: %+v", reports)
	}
	if s.life.phase.wire() != harness.NativeStopped || s.life.exitCode != 3 {
		t.Fatalf("self exit settled as %s with code %d", s.life.phase.wire(), s.life.exitCode)
	}
}

// A stop the supervisor makes is never reported as the harness's own exit,
// whichever path settles the exit first.
func TestSupervisorStopsAreNotReportedAsSelfExits(t *testing.T) {
	for name, stop := range map[string]event{"deadline": evDeadline, "terminated": evTerminate,
		"failed": evFail} {
		t.Run(name, func(t *testing.T) {
			s := watched(t, startIdleNative(t))
			reports := ended(t, s, func() { s.stop(stop) })
			want, _ := causeOf(stop).reported()
			if len(reports) != 1 || reports[0].Cause != want {
				t.Fatalf("stop reports: %+v, want one %q", reports, want)
			}
			if s.life.exitCode == 0 {
				t.Fatal("a forced stop exited the supervisor cleanly")
			}
		})
	}
}

// The execution's deadline ends the harness as a deadline. The harness's
// terminal has no deadline of its own; the supervisor's stops it.
func TestExecutionDeadlineIsReportedAsDeadline(t *testing.T) {
	native := startNative(t, "exec sleep 30", time.Time{})
	s := watched(t, native, func(s *server) { s.deadline = time.Now().Add(300 * time.Millisecond) })
	reports := ended(t, s, func() { go s.watchDeadline() })
	if len(reports) != 1 || reports[0].Cause != harness.NativeExitDeadline {
		t.Fatalf("deadline reports: %+v", reports)
	}
}

// The host stops a late sandbox with a signal, which can come between the
// deadline and the supervisor's next look at its clock. That stop is the
// deadline's too, so it names the open conversation.
func TestASignalAfterTheDeadlineIsReportedAsDeadline(t *testing.T) {
	for want, left := range map[harness.NativeExitCause]time.Duration{
		harness.NativeExitDeadline: -time.Millisecond, harness.NativeExitTerminated: time.Hour} {
		s := watched(t, startIdleNative(t), func(s *server) { s.deadline = time.Now().Add(left) })
		if reports := ended(t, s, s.terminate); len(reports) != 1 || reports[0].Cause != want {
			t.Errorf("signal %s before the deadline: %+v, want %s", left, reports, want)
		}
	}
}

// A harness that dies after input is gated, with no graceful stop in flight,
// still ends the supervisor.
func TestHarnessThatDiesWhileStoppingReachesStopped(t *testing.T) {
	native := startIdleNative(t)
	s := watched(t, native)
	if r := s.gate(); r.Error != "" || r.State != harness.NativeStopping {
		t.Fatalf("gate: %+v", r)
	}
	reports := ended(t, s, func() {
		if err := unix.Kill(-native.PID(), unix.SIGKILL); err != nil {
			t.Error(err)
		}
	})
	if len(reports) != 1 || reports[0].Cause != harness.NativeExitSelf {
		t.Fatalf("exit while stopping reports: %+v", reports)
	}
	if st := s.status(); st.State != harness.NativeStopped {
		t.Fatalf("state after exit while stopping: %s", st.State)
	}
}

// A graceful stop owns the exit it causes: no exit report, a clean exit.
func TestTurnlessStopWritesNoReport(t *testing.T) {
	setTurnlessSettle(t, 0)
	native := startIdleNative(t)
	deadline := time.Now().Add(time.Minute)
	s := watched(t, native, func(s *server) {
		s.config, s.threadID, s.deadline = config{Harness: harness.NativeCodex, Deadline: deadline}, "", deadline
	})
	var r response
	reports := ended(t, s, func() {
		r = s.quiesce()
		if r.State == harness.NativeStopped {
			s.conclude()
		}
	})
	if r.Error != "" || !r.Turnless || len(reports) != 0 || s.life.exitCode != 0 {
		t.Fatalf("turnless stop: %+v reports %+v code %d", r, reports, s.life.exitCode)
	}
}
