package home

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/google/uuid"
)

// startedOn starts a session on this machine and, for a remote destination,
// moves it there.
func startedOn(t *testing.T, s *Service, repo, destination string) string {
	t.Helper()
	id := uuid.NewString()
	startSetup(t, s, id, uuid.NewString(), repo)
	if destination != testLocal {
		if _, err := s.Move(t.Context(), id, uuid.NewString(), destination); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// A placement that cannot answer, such as an unreachable executor, delays no
// other session's exit check: each sweep asks each placement on its own.
func TestAnUnreachablePlacementDelaysNoOtherExitCheck(t *testing.T) {
	t.Parallel()
	// In the bubble the unreachable placement's bound never passes while
	// the test looks: Wait returns once every check has finished or blocks.
	synctest.Test(t, func(t *testing.T) {
		s, local, remote, repo := testService(t)
		held := startedOn(t, s, repo, testRemote)
		exited := startedOn(t, s, repo, testLocal)
		remote.blockExited = true
		local.exited = &session.Exit{Code: 2}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		checks := s.sweepExits(ctx)
		goFor(s, func() { <-checks })
		synctest.Wait()
		if status, err := s.Status(exited); err != nil || status.Phase != string(PhaseFailed) {
			t.Fatalf("the exited session waited for the unreachable placement: %+v %v", status, err)
		}
		// The held session's check is still running, so a second sweep does
		// not start another.
		if _, running := s.exitChecks.Load(held); !running {
			t.Fatal("the unreachable placement's check ended before its bound")
		}
		again := s.sweepExits(ctx)
		goFor(s, func() { <-again })
		cancel()
	})
}

// A session removed while its exit check was failing leaves nothing behind.
func TestRemovedSessionsExitProblemIsCleared(t *testing.T) {
	t.Parallel()
	s, _, _, repo := testService(t)
	kept := startedOn(t, s, repo, testLocal)
	removed := uuid.NewString()
	s.exitProblems.Store(removed, "executor unreachable")
	s.exitProblems.Store(kept, "executor unreachable")
	select {
	case <-s.sweepExits(t.Context()):
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not finish")
	}
	if _, found := s.exitProblems.Load(removed); found {
		t.Fatal("a removed session's exit problem was kept")
	}
}

// A failing exit check is logged once each time its reason changes and once
// when checks succeed again, not on every sweep.
func TestFailedExitCheckIsLoggedOncePerReason(t *testing.T) {
	t.Parallel()
	s, local, _, repo := testService(t)
	var log bytes.Buffer
	s.log = &log
	id := startedOn(t, s, repo, testLocal)
	sweep := func() {
		t.Helper()
		select {
		case <-s.sweepExits(t.Context()):
		case <-time.After(5 * time.Second):
			t.Fatal("sweep did not finish")
		}
	}
	local.exitedErr = errors.New("executor unreachable")
	sweep()
	sweep()
	local.exitedErr = errors.New("executor refused the token")
	sweep()
	local.exitedErr = nil
	sweep()
	sweep()
	got := log.String()
	if strings.Count(got, "Failed to check session "+id+" for an exited agent: executor unreachable") != 1 ||
		strings.Count(got, "Failed to check session "+id+" for an exited agent: executor refused the token") != 1 ||
		strings.Count(got, "Checked session "+id+" for an exited agent again") != 1 {
		t.Fatalf("exit check log: %q", got)
	}
}
