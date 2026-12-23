package main

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/google/uuid"
)

// While a move or recover waits for a sandbox at a cluster, the command says why
// on standard error, once for each reason, and does not blame the agent's turn.
// A service that reports no reason leaves it silent.
func TestAWaitingMoveOrRecoverSaysWhy(t *testing.T) {
	writeKubeconfig(t, "sproozi")
	id := uuid.NewString()
	previousPoll, previousNotice := remoteStartPoll, stopNoticeAfter
	remoteStartPoll, stopNoticeAfter = time.Millisecond, time.Millisecond
	t.Cleanup(func() { remoteStartPoll, stopNoticeAfter = previousPoll, previousNotice })
	for name, test := range map[string]struct {
		args    []string
		reasons []string
		want    []string
	}{
		"move": {[]string{"move", id, "--cluster"}, []string{"its sandbox waits for a node", "\x1b[2Jpulling"},
			[]string{"waits to start: its sandbox waits for a node\n", "pulling\n"}},
		"recover":                  {[]string{"recover", id}, []string{"pulling"}, []string{"waits to start: pulling\n"}},
		"a service with no reason": {[]string{"recover", id}, []string{""}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int64
			answered := make(chan struct{})
			socket := concurrentService(t, func(r home.Request) home.Response {
				status := home.Status{ID: id, Phase: phaseStarting, Harness: "codex", Placement: "local"}
				if r.Action != home.ActionStatus {
					<-answered
					status.Phase = phaseRunning
					return home.Response{Status: &status}
				}
				// Each reason is given several times.
				n := asked.Add(1)
				status.Waiting = test.reasons[min(int(n/5), len(test.reasons)-1)]
				if n == 20 {
					close(answered)
				}
				return home.Response{Status: &status}
			})
			var code int
			var stderr string
			said := captureStderr(t, func() { code, _, stderr = runCLI(append(test.args, testSocketFlag, socket)...) })
			if code != 0 {
				t.Fatalf("exited %d: %s", code, stderr)
			}
			for _, want := range test.want {
				if strings.Count(said, want) != 1 {
					t.Errorf("%q is not said once in %q", want, said)
				}
			}
			if strings.Contains(said, "\x1b") || strings.Contains(said, "current turn") || len(test.want) == 0 && said != "" {
				t.Errorf("said %q", said)
			}
		})
	}
}

// concurrentService answers each connection on its own, as the service does.
func concurrentService(t *testing.T, reply func(home.Request) home.Response) string {
	t.Helper()
	socket := home.SocketPath(testutil.PrivateDir(t))
	l, err := listenTestControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				var request home.Request
				if json.NewDecoder(c).Decode(&request) == nil {
					_ = json.NewEncoder(c).Encode(reply(request))
				}
			}()
		}
	}()
	return socket
}

// status says why a session waits.
func TestStatusSaysWhyASessionWaits(t *testing.T) {
	text := statusText(cmdStatus, home.Status{ID: uuid.NewString(), Phase: phaseStarting,
		Waiting: "its sandbox waits for a node"}, false)
	if !strings.Contains(text, "\nWaiting    its sandbox waits for a node") {
		t.Fatalf("status %q", text)
	}
}
