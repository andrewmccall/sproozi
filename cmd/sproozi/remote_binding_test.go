package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
)

// A pulled session of a project that no longer admits this installation
// hides its phase (info answers denied), but the executor still removes it
// when this machine holds its pull as finished: rm checks that here, as for
// any pulled session, and sends pullFinished only then.
func TestRemoteRemoveOfAPulledSessionOfARevokedProject(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(work.PhasePulled))
	conflict := answerStatus(http.StatusConflict, `{"error":"conflict"}`)
	denied := answerStatus(http.StatusForbidden, `{"error":"denied"}`)

	notHere, _ := fakeService(t, func(home.Request) home.Response {
		return home.Response{Error: "no session", UnknownSession: true}
	})
	f.reply("remove", conflict)
	f.reply("info", denied)
	if code, _, errOut := runCLI("rm", remoteTestID, "--cluster", "--socket", notHere); code != 1 ||
		!strings.Contains(errOut, "conflict") {
		t.Fatalf("revoked, not pulled here: %d %s", code, errOut)
	}
	for _, c := range f.recorded("remove") {
		if strings.Contains(string(c.body), "pullFinished") {
			t.Fatalf("claimed a finished pull it does not hold: %s", c.body)
		}
	}

	here, _ := fakeService(t, func(home.Request) home.Response {
		return home.Response{Status: &home.Status{ID: remoteTestID, Ownership: "home"}}
	})
	f.reply("remove", conflict)
	f.reply("info", denied)
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	if code, out, errOut := runCLI("rm", remoteTestID, "--cluster", "--socket", here); code != 0 ||
		!strings.Contains(out, "Deleted session "+remoteTestID) {
		t.Fatalf("revoked, pulled here: %d %s %s", code, out, errOut)
	}
	removes := f.recorded("remove")
	if last := removes[len(removes)-1]; string(last.body) != `{"id":"`+remoteTestID+`","pullFinished":true}` {
		t.Fatalf("executor received %s", last.body)
	}
}

// A remote session started under a harness, placement name, instructions or
// template the executor no longer has refuses resume and attach with
// conflict. The CLI then says what the session's problem says, and the
// commands that end it, not the phase's usual next step, which the executor
// would refuse again. A phase's own message still wins over any other
// problem, such as a stop waiting for its turn.
func TestARemoteSessionWhoseBindingChangedSaysWhy(t *testing.T) {
	stopped := interactiveView(work.PhaseRetained)
	stopped.Problem = "the executor's instructions " + work.ProblemBindingChanged + "; pull or remove it"
	f := serveFakeExecutor(t, stopped)
	f.reply("resume", answerStatus(http.StatusConflict, `{"error":"conflict"}`))
	code, _, errOut := runCLI("resume", remoteTestID, "--cluster")
	if code != 1 || !strings.Contains(errOut, stopped.Problem) || !strings.Contains(errOut, `"sproozi pull 4215d7d1"`) ||
		!strings.Contains(errOut, `"sproozi rm 4215d7d1 --cluster"`) || strings.Contains(errOut, "continues it") {
		t.Fatalf("resume of a stopped session whose binding changed: %d %s", code, errOut)
	}

	q := &options{cluster: true}
	active := interactiveView(phaseRunning)
	active.Problem = "the executor's template " + work.ProblemBindingChanged +
		"; to end it, restore the previous template, end the session, then change it again"
	if err := q.phaseProblem(active); err == nil || !strings.Contains(err.Error(), active.Problem) ||
		strings.Contains(err.Error(), "attach to it") {
		t.Fatalf("attach to an active session whose binding changed: %v", err)
	}
	// An attach does not wait for a start that never comes.
	unstarted := interactiveView(phaseStarting)
	unstarted.Problem = "the executor's harness " + work.ProblemBindingChanged + "; cancel it"
	f.reply("info", f.answerView(unstarted))
	target, err := resolveRemote(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	attach := &options{cluster: true, cmd: command{name: cmdAttach}}
	if err = attach.waitActive(t.Context(), target, remoteTestID); err == nil ||
		!strings.Contains(err.Error(), unstarted.Problem) {
		t.Fatalf("attach to a session whose binding changed before it started: %v", err)
	}
	waiting := interactiveView(phaseStopping)
	waiting.Problem = "the stop waits for the agent's current turn to finish; " +
		"run stop again to keep waiting, or cancel to force-stop and discard the session"
	if err := q.phaseProblem(waiting); err == nil || !strings.Contains(err.Error(), "is still stopping") {
		t.Fatalf("a stopping session's problem hid its phase's message: %v", err)
	}
}
