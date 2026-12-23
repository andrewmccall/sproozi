package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/andrewmccall/sproozi/internal/workspace"
	"github.com/google/uuid"
)

const remoteTestID = "4215d7d1-68ff-47ed-9dad-dbf1c8317d38"

// ownerCall is one request the fake executor received.
type ownerCall struct {
	action string
	body   []byte
	// frames are an attachment's input frames, after its envelope.
	frames string
}

// --remote is refused as an unknown flag wherever --cluster works, before a
// task file is read, an executor reached or anything written.
func TestRemoteFlagIsRefusedBeforeAnythingHappens(t *testing.T) {
	previous := resolveRemote
	resolveRemote = func(context.Context, string, string) (remoteTarget, error) {
		t.Error("a command with --remote reached a cluster")
		return remoteTarget{}, errors.New("unreachable")
	}
	t.Cleanup(func() { resolveRemote = previous })
	root := filepath.Join(testutil.PrivateDir(t), "root")
	for _, c := range commands {
		if !slices.Contains(c.flags, "cluster") {
			continue
		}
		args := []string{c.name, "--remote", "--root", root}
		if c.session {
			args = append(args, remoteTestID)
		}
		if c.name == cmdRun {
			args = append(args, "--repository", "sproozi", "--task-file", filepath.Join(root, "absent"))
		}
		code, out, errOut := runCLI(args...)
		if code != 2 || out != "" || !strings.Contains(errOut, c.name+" does not accept --remote") {
			t.Errorf("%v exited %d: %q %q", args, code, out, errOut)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("a command with --remote left %s: %v", root, err)
	}
}

// fakeExecutor is a remote executor's owner API: each action answers from
// its queue of replies, or with the session's view.
type fakeExecutor struct {
	mu      sync.Mutex
	calls   []ownerCall
	view    work.View
	replies map[string][]func(http.ResponseWriter)
}

func (f *fakeExecutor) reply(action string, answer func(http.ResponseWriter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[action] = append(f.replies[action], answer)
}

func (f *fakeExecutor) answerView(v work.View) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

func answerStatus(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func (f *fakeExecutor) recorded(action string) []ownerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ownerCall
	for _, c := range f.calls {
		if c.action == action {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeExecutor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, "/work/")
	if action == "attach" {
		f.attach(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, ownerCall{action: action, body: body})
	var answer func(http.ResponseWriter)
	if queue := f.replies[action]; len(queue) > 0 {
		answer, f.replies[action] = queue[0], queue[1:]
	}
	view := f.view
	f.mu.Unlock()
	if answer == nil {
		answer = f.answerView(view)
		if action == "list" {
			answer = func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode([]work.View{view}) }
		}
	}
	answer(w)
}

// attach admits the attachment, acknowledges each write as a native
// terminal does and echoes it as output, until the client ends its input.
func (f *fakeExecutor) attach(w http.ResponseWriter, r *http.Request) {
	reader := bufio.NewReader(r.Body)
	envelope, err := profile.EnvelopeLine(reader)
	if err != nil || !profile.FullDuplex(w) {
		http.Error(w, "bad attachment", http.StatusBadRequest)
		return
	}
	output, err := profile.OpenTerminalOutput(w)
	if err != nil {
		return
	}
	_, _ = io.WriteString(output, "{\"op\":\"attach\",\"state\":\"active\"}\n")
	var frames strings.Builder
	scanner := bufio.NewScanner(profile.NewFrameReader(reader))
	for scanner.Scan() {
		frames.WriteString(scanner.Text() + "\n")
		var frame struct {
			Op   string `json:"op"`
			Data []byte `json:"data"`
		}
		_ = json.Unmarshal(scanner.Bytes(), &frame)
		if frame.Op == "write" {
			ack, _ := json.Marshal(map[string]any{"op": "write", "written": len(frame.Data)})
			echo, _ := json.Marshal(map[string]any{"op": "output", "data": frame.Data})
			// The echo comes first, so it is written before the acknowledgement
			// that lets a detaching client end the attachment.
			_, _ = output.Write(append(append(echo, '\n'), append(ack, '\n')...))
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, ownerCall{action: "attach", body: envelope, frames: frames.String()})
	f.mu.Unlock()
}

// serveFakeExecutor replaces the remote seam with an executor holding view.
func serveFakeExecutor(t *testing.T, view work.View) *fakeExecutor {
	t.Helper()
	f := &fakeExecutor{view: view, replies: map[string][]func(http.ResponseWriter){}}
	server := httptest.NewUnstartedServer(f)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	previous := resolveRemote
	resolveRemote = func(context.Context, string, string) (remoteTarget, error) {
		client, err := profile.Connect(profile.Connection{Origin: server.URL, Token: strings.Repeat("t", 32),
			Roots: roots, MaxCheckpointBytes: 1 << 20})
		if err != nil {
			return remoteTarget{}, err
		}
		return remoteTarget{Name: testExecutor, Client: work.ClientFor(client), MaxCheckpointBytes: 1 << 20}, nil
	}
	t.Cleanup(func() { resolveRemote = previous })
	// Remote commands read no installation on this machine.
	t.Setenv("SPROOZI_ROOT", filepath.Join(testutil.PrivateDir(t), "absent"))
	return f
}

func interactiveView[P ~string](phase P) work.View {
	return work.View{ID: remoteTestID, ExecutionID: remoteTestID, AllocationID: uuid.NewString(),
		Mode: work.ModeInteractive, Harness: "codex", Phase: work.Phase(phase)}
}

// A --cluster run without a task is an interactive session; one with a task
// stays a task, and combinations that mix them are refused.
func TestRemoteRunWithoutATaskIsInteractive(t *testing.T) {
	q, err := parse([]string{cmdRun, "--cluster", "--repository", "sproozi"})
	if err != nil || q.task != "" || q.path != "" || !q.cluster {
		t.Fatalf("interactive run: %+v %v", q, err)
	}
	q, err = parse([]string{cmdRun, "--cluster", "--project", "sproozi-dev", "repo", "-d", "--include-ignored", ".env"})
	if wd, _ := os.Getwd(); err != nil || q.path != filepath.Join(wd, "repo") || !q.detach ||
		!slices.Equal(q.includeIgnored, []string{".env"}) {
		t.Fatalf("upload run: %+v %v", q, err)
	}
	if _, err = parse([]string{cmdResume, "abc", "--cluster", "--max-duration", deadline.NoneArg, "-d"}); err != nil {
		t.Fatalf("remote resume: %v", err)
	}
	t.Setenv("SPROOZI_ROOT", filepath.Join(testutil.PrivateDir(t), "absent"))
	for want, args := range map[string][]string{
		"a --cluster run needs --repository NAME or --project ID": {"run", "--cluster"},
		"a --cluster task works in the cluster's approved repository; leave out PATH": {
			"run", "--cluster", "--repository", "r", "repo", "--task", "x"},
		"--detach applies to an interactive --cluster run": {"run", "--cluster", "--repository", "r", "--task", "x", "-d"},
		"--include-ignored applies only to a PATH this command uploads": {
			"run", "--cluster", "--repository", "r", "--include-ignored", ".env"},
		"choose PATH or --workspace-from": {"run", "--cluster", "--repository", "r", "repo", "--workspace-from",
			remoteTestID, "--checkpoint-digest", "sha256:x", "--revision", "abc"},
		"a session in a cluster takes no agent arguments": {"resume", "abc", "--cluster", "--", "-x"},
		"--login applies to a session on this machine":    {"run", "--cluster", "--repository", "r", "--login", "x"},
	} {
		code, _, stderr := runCLI(args...)
		if code != 2 || !strings.Contains(stderr, want) {
			t.Errorf("%v exited %d without %q: %q", args, code, want, stderr)
		}
	}
}

// Ctrl-] ends a remote attachment and leaves the session running: the
// executor received the typed input and no stop or cancellation.
func TestRemoteAttachDetachesOnCtrlBracketAndLeavesTheSessionRunning(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	target, err := resolveRemote(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	q := &options{cluster: true}
	var output bytes.Buffer
	sizes := make(chan home.TerminalSize, 1)
	sizes <- home.TerminalSize{Rows: 24, Columns: 80}
	attached := false
	connect := q.remoteAttachment(target, remoteTestID)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = connect(ctx, strings.NewReader("hi\x1dignored"), &output, sizes, func() { attached = true })
	if err != nil || !attached {
		t.Fatalf("attachment ended with %v (attached %v)", err, attached)
	}
	testutil.Eventually(10*time.Second, func() bool { return len(f.recorded("attach")) != 0 })
	calls := f.recorded("attach")
	if len(calls) != 1 || string(calls[0].body) != `{"id":"`+remoteTestID+"\"}\n" ||
		!strings.Contains(calls[0].frames, `{"op":"write","data":"aGk="}`) || strings.Contains(calls[0].frames, "aWdub3Jl") {
		t.Fatalf("executor received %+v", calls)
	}
	if output.String() != "hi" {
		t.Fatalf("terminal output %q", output.String())
	}
	if len(f.recorded("stop")) != 0 || len(f.recorded("cancel")) != 0 {
		t.Fatal("detaching stopped the session")
	}
	if detachedLine(remoteTestID, q.remoteFlags()) != "Left session "+remoteTestID+
		". Back to it: sproozi attach 4215d7d1 --cluster   Stop it: sproozi stop 4215d7d1 --cluster   "+
		"List: sproozi ls --cluster" {
		t.Fatalf("detached line %q", detachedLine(remoteTestID, q.remoteFlags()))
	}
}

// A remote session is attached only once it runs; one that stopped is named
// with the command that continues it.
func TestRemoteAttachWaitsForTheSessionToStart(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	f.reply("info", f.answerView(interactiveView(phaseStarting)))
	f.reply("info", f.answerView(interactiveView(phaseActivating)))
	target, err := resolveRemote(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	previous := remoteStartPoll
	remoteStartPoll = time.Millisecond
	t.Cleanup(func() { remoteStartPoll = previous })
	q := &options{cluster: true, cmd: command{name: cmdAttach}}
	stderr := captureStderr(t, func() {
		if err = q.waitActive(t.Context(), target, remoteTestID); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(stderr, "Waiting for session 4215d7d1 to start") || len(f.recorded("info")) != 3 {
		t.Fatalf("waited %d times: %q", len(f.recorded("info")), stderr)
	}
	stopped := interactiveView(work.PhaseRetained)
	f.reply("info", f.answerView(stopped))
	err = q.waitActive(t.Context(), target, remoteTestID)
	want := `session ` + remoteTestID + ` is stopped; "sproozi resume 4215d7d1 --cluster" continues it`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("stopped session: %v", err)
	}
}

// While a cluster's session waits to start, attach says why, once for each
// reason, and none of its text can drive the terminal. An older executor gives
// no reason.
func TestRemoteAttachSaysWhyTheSessionWaits(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	starting := func(problem string) work.View {
		v := interactiveView(phaseStarting)
		v.Problem = problem
		return v
	}
	for _, problem := range []string{"", "it waits to start: its sandbox waits for a node",
		"it waits to start: its sandbox waits for a node", "it waits to start: \x1b[2Jpulling"} {
		f.reply("info", f.answerView(starting(problem)))
	}
	target, err := resolveRemote(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	previous := remoteStartPoll
	remoteStartPoll = time.Millisecond
	t.Cleanup(func() { remoteStartPoll = previous })
	q := &options{cluster: true, cmd: command{name: cmdAttach}}
	stderr := captureStderr(t, func() {
		if err = q.waitActive(t.Context(), target, remoteTestID); err != nil {
			t.Error(err)
		}
	})
	if strings.Count(stderr, "Session 4215d7d1: it waits to start: its sandbox waits for a node\n") != 1 ||
		!strings.Contains(stderr, "pulling") || strings.Contains(stderr, "\x1b") || strings.Count(stderr, "\n") != 3 {
		t.Fatalf("attach said %q", stderr)
	}
}

// stop waits for the agent's turn: while the executor answers stopping, the
// CLI says what it waits for and repeats the same operation.
func TestRemoteStopShowsTheWaitingNoticeAndRepeatsTheSameOperation(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	waiting := interactiveView(phaseStopping)
	waiting.Problem = "the stop waits for Claude Code to close its dialog"
	f.reply("stop", f.answerView(waiting))
	f.reply("stop", f.answerView(waiting))
	f.reply("stop", f.answerView(interactiveView(work.PhaseRetained)))
	previous := remoteStopRetry
	remoteStopRetry = time.Millisecond
	t.Cleanup(func() { remoteStopRetry = previous })
	var code int
	var out, errOut string
	stderr := captureStderr(t, func() { code, out, errOut = runCLI("stop", "4215", "--cluster") })
	if code != 0 || !strings.Contains(out, "Stopped session "+remoteTestID+"; its work is kept.") ||
		!strings.Contains(out, "sproozi resume 4215d7d1 --cluster") {
		t.Fatalf("stop exited %d: %s %s", code, out, errOut)
	}
	if strings.Count(stderr, "Waiting for the agent in session 4215d7d1 to finish its current turn or command; "+
		"run \"sproozi cancel 4215d7d1 --cluster\" in another terminal to stop it now instead, "+
		"which discards the session.") != 1 {
		t.Fatalf("notice %q", stderr)
	}
	if strings.Count(stderr, "Session 4215d7d1 is still stopping: "+waiting.Problem+"\n") != 1 {
		t.Fatalf("the reason is not given once: %q", stderr)
	}
	stops := f.recorded("stop")
	operations := make([]string, 0, len(stops))
	for _, c := range stops {
		var r struct {
			ID          string `json:"id"`
			OperationID string `json:"operationId"`
		}
		if err := json.Unmarshal(c.body, &r); err != nil || r.ID != remoteTestID {
			t.Fatalf("stop body %s", c.body)
		}
		operations = append(operations, r.OperationID)
	}
	if len(operations) != 3 || !work.CanonicalID(operations[0]) || operations[1] != operations[0] ||
		operations[2] != operations[0] {
		t.Fatalf("stop operations %v", operations)
	}
}

// A stop request waits as long as the executor's stop may take, so the CLI
// says why it waits after stopNoticeAfter, as a local stop does, even while
// its one request has not been answered yet.
func TestRemoteStopShowsTheWaitingNoticeWhileItsRequestWaits(t *testing.T) {
	const notice = "Waiting for the agent in session 4215d7d1 to finish its current turn or command;"
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	answer := f.answerView(interactiveView(work.PhaseRetained))
	// The executor answers only once the CLI has shown the notice.
	written, noticed := watchStderr(t, notice)
	f.reply("stop", func(w http.ResponseWriter) {
		select {
		case <-noticed:
		case <-time.After(30 * time.Second):
			t.Error("the CLI showed no notice while its stop request waited")
		}
		answer(w)
	})
	previous := stopNoticeAfter
	stopNoticeAfter = 50 * time.Millisecond
	t.Cleanup(func() { stopNoticeAfter = previous })
	code, out, errOut := runCLI("stop", "4215", "--cluster")
	stderr := written()
	if code != 0 || !strings.Contains(out, "Stopped session "+remoteTestID+"; its work is kept.") {
		t.Fatalf("stop exited %d: %s %s", code, out, errOut)
	}
	if strings.Count(stderr, notice) != 1 || len(f.recorded("stop")) != 1 {
		t.Fatalf("notice %q after %d requests", stderr, len(f.recorded("stop")))
	}
}

// dropConnection answers a request by closing its connection, as a broken
// port-forward does.
func dropConnection(t *testing.T) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}
}

// A dropped connection leaves the stop running on the executor, so stop
// asks again with the same operation, through a new connection, and reports
// the result.
func TestRemoteStopRetriesADroppedConnection(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	f.reply("stop", dropConnection(t))
	f.reply("stop", dropConnection(t))
	f.reply("stop", f.answerView(interactiveView(work.PhaseRetained)))
	previous := remoteStopRetry
	remoteStopRetry = time.Millisecond
	t.Cleanup(func() { remoteStopRetry = previous })
	var code int
	var out, errOut string
	captureStderr(t, func() { code, out, errOut = runCLI("stop", "4215", "--cluster") })
	if code != 0 || !strings.Contains(out, "Stopped session "+remoteTestID+"; its work is kept.") {
		t.Fatalf("stop exited %d: %s %s", code, out, errOut)
	}
	stops := f.recorded("stop")
	if len(stops) != 3 || string(stops[0].body) != string(stops[2].body) {
		t.Fatalf("stop asked %d times, first %s, last %s", len(stops), stops[0].body, stops[len(stops)-1].body)
	}
}

// Connections that keep failing are an unreachable executor, not a drop:
// stop gives up after a few and names the operation to repeat.
func TestRemoteStopGivesUpOnAConnectionThatKeepsFailing(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	for range remoteStopDrops + 1 {
		f.reply("stop", dropConnection(t))
	}
	previous := remoteStopRetry
	remoteStopRetry = time.Millisecond
	t.Cleanup(func() { remoteStopRetry = previous })
	var code int
	var errOut string
	captureStderr(t, func() { code, _, errOut = runCLI("stop", "4215", "--cluster") })
	if code == 0 || len(f.recorded("stop")) != remoteStopDrops+1 {
		t.Fatalf("stop exited %d after %d requests: %s", code, len(f.recorded("stop")), errOut)
	}
}

// The waiting notice prints once, and never once the result is decided, even
// from a timer that fired as the answer arrived.
func TestRemoteStopNoticeNeverFollowsTheResult(t *testing.T) {
	var out strings.Builder
	n := &stopNotice{out: &out, text: "waiting\n"}
	n.notify()
	n.notify()
	if out.String() != "waiting\n" {
		t.Fatalf("notice printed %q", out.String())
	}
	out.Reset()
	late := &stopNotice{out: &out, text: "waiting\n"}
	late.finish()
	late.notify()
	if out.Len() != 0 {
		t.Fatalf("notice after the result: %q", out.String())
	}
}

// Each resume is a new operation; a repeated one names its operation.
func TestRemoteResumeUsesANewOperation(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(work.PhaseRetained))
	resumed := interactiveView(phaseStarting)
	resumed.ExecutionID = uuid.NewString()
	f.reply("resume", f.answerView(resumed))
	f.reply("resume", f.answerView(resumed))
	for range 2 {
		if code, out, errOut := runCLI("resume", "4215", "--cluster", "-d", "--max-duration", "2h"); code != 0 ||
			!strings.Contains(out, "Resumed session "+remoteTestID) ||
			!strings.Contains(out, "Connect with: sproozi attach 4215d7d1 --cluster") {
			t.Fatalf("resume exited %d: %s %s", code, out, errOut)
		}
	}
	resumes := f.recorded("resume")
	operations := make([]string, 0, len(resumes))
	for _, c := range resumes {
		var r struct {
			ID          string `json:"id"`
			OperationID string `json:"operationId"`
			MaxDuration string `json:"maxDuration"`
		}
		if err := json.Unmarshal(c.body, &r); err != nil || r.ID != remoteTestID || r.MaxDuration != "2h" {
			t.Fatalf("resume body %s", c.body)
		}
		operations = append(operations, r.OperationID)
	}
	if len(operations) != 2 || operations[0] == operations[1] || !work.CanonicalID(operations[0]) ||
		operations[0] == remoteTestID {
		t.Fatalf("resume operations %v", operations)
	}
	// A dropped answer names the operation to repeat.
	f.reply("resume", answerStatus(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	op := uuid.NewString()
	code, _, errOut := runCLI("resume", "4215", "--cluster", "-d", "--operation", op)
	if code != 1 || !strings.Contains(errOut, "repeat the command with --operation "+op) {
		t.Fatalf("lost resume %d: %s", code, errOut)
	}
}

// A stop refused for an open dialog names the attach that closes it, and no
// operation to repeat, as nothing began.
func TestRemoteStopRefusedForAnOpenDialogNamesTheAttach(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView("active"))
	f.reply("stop", answerStatus(http.StatusConflict, `{"error":"dialog_open"}`))
	code, _, errOut := runCLI("stop", remoteTestID, "--cluster")
	if code != 1 || !strings.Contains(errOut, `attach with "sproozi attach 4215d7d1 --cluster"`) ||
		!strings.Contains(errOut, `"sproozi cancel 4215d7d1 --cluster"`) ||
		strings.Contains(errOut, "--operation") {
		t.Fatalf("refused stop exited %d: %s", code, errOut)
	}
}

// A cancel the cluster refused has a known outcome, so it gets no retry hint;
// an unknown outcome's hint checks the same cluster, not this machine.
func TestRemoteCancelRetriesOnlyAnUnknownOutcomeOnTheSameCluster(t *testing.T) {
	for _, refusal := range []struct {
		status int
		body   string
	}{{http.StatusConflict, `{"error":"conflict"}`}, {http.StatusForbidden, `{"error":"denied"}`}} {
		f := serveFakeExecutor(t, interactiveView(work.PhaseRetained))
		f.reply("cancel", answerStatus(refusal.status, refusal.body))
		code, _, errOut := runCLI("cancel", remoteTestID, "--cluster")
		if code != 1 || strings.Contains(errOut, "outcome is unknown") || strings.Contains(errOut, "--operation") {
			t.Errorf("refused cancel (HTTP %d) exited %d: %s", refusal.status, code, errOut)
		}
	}
	f := serveFakeExecutor(t, interactiveView(work.PhaseRetained))
	f.reply("cancel", answerStatus(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	op := uuid.NewString()
	code, _, errOut := runCLI("cancel", remoteTestID, "--cluster", "--operation", op)
	if code != 1 || !strings.Contains(errOut, `check with "sproozi status `+remoteTestID+` --cluster"`) ||
		!strings.Contains(errOut, "repeat the command with --operation "+op) {
		t.Errorf("lost cancel exited %d: %s", code, errOut)
	}
}

// gitRepository makes a committed repository at a new directory, with Git
// reading no configuration of the developer's.
func gitRepository(t *testing.T, commit bool) string {
	t.Helper()
	t.Setenv("HOME", testutil.PrivateDir(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := testutil.PrivateDir(t)
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
			"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "--quiet")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if commit {
		run("add", "README.md", ".gitignore")
		run("commit", "--quiet", "-m", "first")
	}
	return dir
}

// run --cluster PATH captures the repository as a local run does and uploads
// it; the repository still names what the session belongs to.
func TestRemoteRunUploadsTheLocalRepository(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseStarting))
	dir := gitRepository(t, true)
	code, out, errOut := runCLI("run", "--cluster", "--repository", "sproozi", dir, "-d", "--include-ignored", ".env",
		"--max-duration", deadline.NoneArg)
	if code != 0 || !strings.Contains(out, "Started session "+remoteTestID) {
		t.Fatalf("run exited %d: %s %s", code, out, errOut)
	}
	runs := f.recorded("run")
	if len(runs) != 1 {
		t.Fatalf("submitted %d runs", len(runs))
	}
	var submitted work.Submit
	if err := json.Unmarshal(runs[0].body, &submitted); err != nil {
		t.Fatal(err)
	}
	if submitted.Mode != work.ModeInteractive || submitted.Task != "" || submitted.Repository != "sproozi" ||
		submitted.MaxDuration != deadline.NoneArg || len(submitted.Workspace) == 0 || !work.CanonicalID(submitted.RequestID) {
		t.Fatalf("submission %+v", submitted)
	}
	restored := filepath.Join(testutil.PrivateDir(t), "restored")
	if err := workspace.Restore(t.Context(), submitted.Workspace, restored, 1<<20); err != nil {
		t.Fatalf("upload is not a valid capture: %v", err)
	}
	for _, name := range []string{"README.md", ".env"} {
		if _, err := os.Stat(filepath.Join(restored, name)); err != nil {
			t.Fatalf("upload lost %s: %v", name, err)
		}
	}
}

// A repository a local run refuses is refused before anything is sent.
func TestRemoteRunRefusesAnUnsupportedRepository(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseStarting))
	dir := gitRepository(t, false)
	code, _, errOut := runCLI("run", "--cluster", "--repository", "sproozi", dir)
	if code != 1 || !strings.Contains(errOut, "the repository has no commits; make a first commit in "+dir) {
		t.Fatalf("unborn repository: %d %s", code, errOut)
	}
	code, _, errOut = runCLI("run", "--cluster", "--repository", "sproozi", testutil.PrivateDir(t))
	if code != 1 || !strings.Contains(errOut, "ordinary Git directory required") {
		t.Fatalf("plain directory: %d %s", code, errOut)
	}
	if len(f.recorded("run")) != 0 {
		t.Fatal("an unsupported repository was submitted")
	}
}

// An interactive run that does not attach still names its session.
func TestRemoteRunWithoutATerminalDoesNotAttach(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseStarting))
	var code int
	var out string
	stderr := captureStderr(t, func() { code, out, _ = runCLI("run", "--cluster", "--repository", "sproozi") })
	if code != 0 || !strings.Contains(out, "Started session "+remoteTestID) ||
		!strings.Contains(stderr, "did not attach; run \"sproozi attach 4215d7d1 --cluster\" from a terminal") {
		t.Fatalf("run exited %d: %s %s", code, out, stderr)
	}
	if len(f.recorded("attach")) != 0 {
		t.Fatal("attached without a terminal")
	}
}

// An executor older than interactive sessions refuses them; the CLI says to
// update it, not to retry.
func TestOldExecutorNamesTheUpdate(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	f.reply("run", answerStatus(http.StatusBadRequest, `{"error":"invalid_request"}`))
	code, _, errOut := runCLI("run", "--cluster", "--repository", "sproozi", "-d")
	if code != 1 || !strings.Contains(errOut, "update the executor") || strings.Contains(errOut, "--operation") {
		t.Fatalf("old executor run: %d %s", code, errOut)
	}
	f.reply("stop", answerStatus(http.StatusNotFound, "404 page not found"))
	code, _, errOut = runCLI("stop", remoteTestID, "--cluster")
	if code != 1 || !strings.Contains(errOut, "older than \"sproozi stop --cluster\"") ||
		!strings.Contains(errOut, "update the executor") {
		t.Fatalf("old executor stop: %d %s", code, errOut)
	}
}

// executorFor makes the fake executor describe itself as running kind.
func executorFor(t *testing.T, kind harness.NativeKind) {
	t.Helper()
	previous := resolveRemote
	resolveRemote = func(ctx context.Context, kubeContext, namespace string) (remoteTarget, error) {
		target, err := previous(ctx, kubeContext, namespace)
		target.Harness = kind
		return target, err
	}
	t.Cleanup(func() { resolveRemote = previous })
}

// A refused harness names the executor's harness and the one requested, and
// how to reach the other executor; a refused task for the executor's own
// harness comes from an executor older than this release.
func TestRemoteRunNamesTheExecutorsHarness(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(phaseRunning))
	executorFor(t, harness.NativeClaude)
	f.reply("run", answerStatus(http.StatusUnprocessableEntity, `{"error":"unsupported"}`))
	code, _, errOut := runCLI("run", "--cluster", "--repository", "sproozi", "--harness", "codex", "-d")
	if code != 1 || !strings.Contains(errOut, "runs claude-code, not codex") ||
		!strings.Contains(errOut, "--harness claude-code") || !strings.Contains(errOut, "--namespace") ||
		strings.Contains(errOut, "--operation") {
		t.Fatalf("mismatched interactive run: %d %s", code, errOut)
	}
	f.reply("run", answerStatus(http.StatusUnprocessableEntity, `{"error":"unsupported"}`))
	code, _, errOut = runCLI("run", "--cluster", "--repository", "sproozi", "--harness", "claude-code",
		"--task", "fix it")
	if code != 1 || strings.Contains(errOut, "but not tasks") || !strings.Contains(errOut, "refused a claude-code task") ||
		!strings.Contains(errOut, "update the executor") || !strings.Contains(errOut, "leave out --task") ||
		strings.Contains(errOut, "--operation") {
		t.Fatalf("Claude task: %d %s", code, errOut)
	}
}

// A task takes no stop, resume or attach; the CLI says how a task ends.
func TestRemoteTaskRefusesInteractiveActions(t *testing.T) {
	task := interactiveView(phaseRunning)
	task.Mode = ""
	f := serveFakeExecutor(t, task)
	f.reply("stop", answerStatus(http.StatusUnprocessableEntity, `{"error":"unsupported"}`))
	code, _, errOut := runCLI("stop", remoteTestID, "--cluster")
	if code != 1 || !strings.Contains(errOut, "is a task") {
		t.Fatalf("task stop: %d %s", code, errOut)
	}
}

// A full executor's refusal says what is full and how to make room; nothing
// started, so it names no operation to repeat.
func TestRemoteFullExecutorNamesTheRemedy(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(work.PhaseRetained))
	f.reply("run", answerStatus(http.StatusInsufficientStorage, `{"error":"retention_full"}`))
	code, _, errOut := runCLI("run", "--cluster", "--repository", "sproozi", "--task", "fix it")
	if code != 1 || !strings.Contains(errOut, "retainedBytes") || !strings.Contains(errOut, "sproozi rm ID --cluster") ||
		strings.Contains(errOut, "--operation") || strings.Contains(errOut, "unavailable") {
		t.Fatalf("full run: %d %s", code, errOut)
	}
	f.reply("run", answerStatus(http.StatusInsufficientStorage, `{"error":"sessions_full"}`))
	code, _, errOut = runCLI("run", "--cluster", "--repository", "sproozi", "-d")
	if code != 1 || !strings.Contains(errOut, "maximum number of sessions") || strings.Contains(errOut, "--operation") {
		t.Fatalf("full interactive run: %d %s", code, errOut)
	}
	f.reply("resume", answerStatus(http.StatusInsufficientStorage, `{"error":"retention_full"}`))
	code, _, errOut = runCLI("resume", remoteTestID, "--cluster", "-d")
	if code != 1 || !strings.Contains(errOut, "retainedBytes") || strings.Contains(errOut, "--operation") {
		t.Fatalf("full resume: %d %s", code, errOut)
	}
	f.reply("resume", answerStatus(http.StatusInsufficientStorage, `{"error":"executions_full"}`))
	code, _, errOut = runCLI("resume", remoteTestID, "--cluster", "-d")
	if code != 1 || !strings.Contains(errOut, "maximum number of executions") || strings.Contains(errOut, "--operation") {
		t.Fatalf("resume at the execution cap: %d %s", code, errOut)
	}
}

// rm --cluster removes a cluster's session; a refusal says why in local rm's
// words, with the commands that reach the cluster.
func TestRemoteRemove(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(work.PhaseRetained))
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	code, out, errOut := runCLI("rm", "4215", "--cluster")
	if code != 0 || !strings.Contains(out, "Deleted session "+remoteTestID+" from cluster "+testExecutor+".") {
		t.Fatalf("rm exited %d: %s %s", code, out, errOut)
	}
	if removes := f.recorded("remove"); len(removes) != 1 || string(removes[0].body) != `{"id":"`+remoteTestID+`"}` {
		t.Fatalf("executor received %+v", removes)
	}
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	if code, out, _ = runCLI("rm", remoteTestID, "--cluster", "--json"); code != 0 ||
		!strings.Contains(out, `"id"`) || !strings.Contains(out, remoteTestID) || strings.Contains(out, "Deleted") {
		t.Fatalf("rm --json exited %d: %s", code, out)
	}

	for phase, want := range map[work.Phase]string{
		work.Phase(phaseRunning): `session ` + remoteTestID + ` is running; stop it with "sproozi stop 4215d7d1 --cluster" ` +
			`or "sproozi cancel 4215d7d1 --cluster" first`,
		work.Phase(phaseUnknownStop): `session ` + remoteTestID + ` has unfinished work (unknown-stop); run ` +
			`"sproozi recover 4215d7d1 --cluster", then remove it`,
		work.Phase(phaseStarting): `session ` + remoteTestID + ` is preparing; wait for it to finish, then remove it`,
		work.PhaseExporting: `session ` + remoteTestID + ` is still being pulled; finish with "sproozi pull 4215d7d1" ` +
			`before removing it`,
	} {
		f.reply("remove", answerStatus(http.StatusConflict, `{"error":"conflict"}`))
		f.reply("info", f.answerView(interactiveView(phase)))
		if code, _, errOut = runCLI("rm", remoteTestID, "--cluster"); code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("rm of a %s session exited %d: %s", phase, code, errOut)
		}
	}

	// A task takes no stop: it is cancelled, or left to finish. It is active
	// while its turn runs and stopping while its answer is recorded.
	for _, phase := range []string{phaseRunning, phaseStopping} {
		task := interactiveView(phase)
		task.Mode = ""
		f.reply("remove", answerStatus(http.StatusConflict, `{"error":"conflict"}`))
		f.reply("info", f.answerView(task))
		want := `session ` + remoteTestID + ` is a task that is still running; wait for it to finish, or cancel it ` +
			`with "sproozi cancel 4215d7d1 --cluster", then remove it`
		if code, _, errOut = runCLI("rm", remoteTestID, "--cluster"); code != 1 || !strings.Contains(errOut, want) ||
			strings.Contains(errOut, "sproozi stop") {
			t.Errorf("rm of a %s task exited %d: %s", phase, code, errOut)
		}
	}

	// A session another, unstarted one starts from names that one.
	dependant := interactiveView(phaseStarting)
	dependant.ID = "9b7c4a8e-1d2f-4c3b-8a6e-5f4d3c2b1a09"
	dependant.WorkspaceFrom = &work.RevisionSource{SessionID: remoteTestID}
	f.reply("remove", answerStatus(http.StatusConflict, `{"error":"conflict"}`))
	f.reply("info", f.answerView(interactiveView(work.PhaseRetained)))
	f.reply("list", func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode([]work.View{interactiveView(work.PhaseRetained), dependant})
	})
	want := `session 9b7c4a8e-1d2f-4c3b-8a6e-5f4d3c2b1a09 starts from session ` + remoteTestID + ` and has not ` +
		`started yet; wait for it to start, or cancel it with "sproozi cancel 9b7c4a8e --cluster", then remove ` +
		`session ` + remoteTestID
	if code, _, errOut = runCLI("rm", remoteTestID, "--cluster"); code != 1 || !strings.Contains(errOut, want) {
		t.Errorf("rm of a session another starts from exited %d: %s", code, errOut)
	}

	f.reply("remove", answerStatus(http.StatusNotFound, "404 page not found"))
	if code, _, errOut = runCLI("rm", remoteTestID, "--cluster"); code != 1 ||
		!strings.Contains(errOut, "older than \"sproozi rm --cluster\"") {
		t.Fatalf("old executor rm: %d %s", code, errOut)
	}
	f.reply("remove", answerStatus(http.StatusServiceUnavailable, `{"error":"unavailable"}`))
	if code, _, errOut = runCLI("rm", remoteTestID, "--cluster"); code != 1 ||
		!strings.Contains(errOut, `run "sproozi rm 4215d7d1 --cluster" again`) || strings.Contains(errOut, "--operation") {
		t.Fatalf("lost rm: %d %s", code, errOut)
	}
}

// A pulled session is removed from the cluster only when this machine's
// service holds its pull as finished: the cluster then no longer answers a
// repeated claim.
func TestRemoteRemoveOfAPulledSessionNeedsThePullFinishedHere(t *testing.T) {
	f := serveFakeExecutor(t, interactiveView(work.PhasePulled))
	conflict := answerStatus(http.StatusConflict, `{"error":"conflict"}`)

	f.reply("remove", conflict)
	// A control address nothing listens on: a socket path on Unix, a pipe name
	// on Windows.
	code, _, errOut := runCLI("rm", remoteTestID, "--cluster", "--socket", home.SocketPath(testutil.PrivateDir(t)))
	if code != 1 || !strings.Contains(errOut, "the Sproozi service on this machine is not running") ||
		!strings.Contains(errOut, "sproozi service start") {
		t.Fatalf("pulled, no service: %d %s", code, errOut)
	}

	for ownership, want := range map[string]string{
		"": `the Sproozi service on this machine does not hold it, so the cluster's record cannot be removed from ` +
			`here`,
		"source": `session ` + remoteTestID + ` is still being pulled to this machine; finish with "sproozi pull ` +
			`4215d7d1", then remove it`,
	} {
		socket, _ := fakeService(t, func(home.Request) home.Response {
			if ownership == "" {
				return home.Response{Error: "no session", UnknownSession: true}
			}
			return home.Response{Status: &home.Status{ID: remoteTestID, Ownership: ownership}}
		})
		f.reply("remove", conflict)
		if code, _, errOut = runCLI("rm", remoteTestID, "--cluster", "--socket", socket); code != 1 ||
			!strings.Contains(errOut, want) {
			t.Errorf("pulled, local ownership %q: %d %s", ownership, code, errOut)
		}
	}
	for _, c := range f.recorded("remove") {
		if strings.Contains(string(c.body), "pullFinished") {
			t.Fatalf("claimed a finished pull it does not hold: %s", c.body)
		}
	}

	socket, requests := fakeService(t, func(home.Request) home.Response {
		return home.Response{Status: &home.Status{ID: remoteTestID, Ownership: "home"}}
	})
	f.reply("remove", conflict)
	f.reply("remove", answerStatus(http.StatusOK, `{"id":"`+remoteTestID+`"}`))
	if code, out, errOut := runCLI("rm", remoteTestID, "--cluster", "--socket", socket); code != 0 ||
		!strings.Contains(out, "Deleted session "+remoteTestID) {
		t.Fatalf("pulled and held here: %d %s %s", code, out, errOut)
	}
	removes := f.recorded("remove")
	if last := removes[len(removes)-1]; string(last.body) != `{"id":"`+remoteTestID+`","pullFinished":true}` {
		t.Fatalf("executor received %s", last.body)
	}
	if len(*requests) != 1 || (*requests)[0].Action != home.ActionStatus || (*requests)[0].ID != remoteTestID {
		t.Fatalf("service received %+v", *requests)
	}
}

// A remote status names an interactive session and its agent's failed exit.
func TestRemoteStatusShowsModeAndExit(t *testing.T) {
	failed := interactiveView(work.PhaseFailed)
	failed.Exit = &session.Exit{Code: 2, Output: "bad flag"}
	serveFakeExecutor(t, failed)
	code, out, errOut := runCLI("status", remoteTestID, "--cluster")
	if code != 0 || !strings.Contains(out, "Mode       interactive") || !strings.Contains(out, "Exited     code 2") ||
		!strings.Contains(out, "bad flag") {
		t.Fatalf("status exited %d: %s %s", code, out, errOut)
	}
}

// watchStderr sends os.Stderr to a pipe until the test ends and closes
// noticed once what was written contains text. written ends the capture and
// returns everything written.
func watchStderr(t *testing.T, text string) (written func() string, noticed <-chan struct{}) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = writer
	seen := make(chan struct{})
	var all bytes.Buffer
	read := make(chan struct{})
	go func() {
		defer close(read)
		shown := false
		buf := make([]byte, 4096)
		for {
			n, err := reader.Read(buf)
			all.Write(buf[:n])
			if !shown && strings.Contains(all.String(), text) {
				close(seen)
				shown = true
			}
			if err != nil {
				return
			}
		}
	}()
	var once sync.Once
	written = func() string {
		once.Do(func() {
			os.Stderr = previous
			_ = writer.Close()
			<-read
		})
		return all.String()
	}
	t.Cleanup(func() { written() })
	return written, seen
}
