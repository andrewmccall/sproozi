package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/work"
)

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
	code, _, errOut := runCLI("resume", remoteTestID, "--remote")
	if code != 1 || !strings.Contains(errOut, stopped.Problem) || !strings.Contains(errOut, `"sproozi pull 4215d7d1"`) ||
		!strings.Contains(errOut, `"sproozi rm 4215d7d1 --remote"`) || strings.Contains(errOut, "continues it") {
		t.Fatalf("resume of a stopped session whose binding changed: %d %s", code, errOut)
	}

	q := &options{remote: true}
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
	attach := &options{remote: true, cmd: command{name: cmdAttach}}
	if err = attach.waitActive(t.Context(), target, remoteTestID); err == nil ||
		!strings.Contains(err.Error(), unstarted.Problem) {
		t.Fatalf("attach to a session whose binding changed before it started: %v", err)
	}
	waiting := interactiveView(phaseStopping)
	waiting.Problem = "the stop waits for the agent's current turn to finish; run stop again with the same operation, or cancel"
	if err := q.phaseProblem(waiting); err == nil || !strings.Contains(err.Error(), "is still stopping") {
		t.Fatalf("a stopping session's problem hid its phase's message: %v", err)
	}
}
