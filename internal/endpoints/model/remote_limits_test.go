package model_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

// heldRequest sends all of a request but the last byte of its body, calls
// between once the gateway has let the request begin, sends the rest and returns
// the status.
func heldRequest(t *testing.T, server *httptest.Server, request, body string, begun <-chan struct{}, between func()) int {
	t.Helper()
	connection, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	_ = connection.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = fmt.Fprintf(connection, "%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		request, remoteWorkerJWT, len(body), body[:len(body)-1])
	select {
	case <-begun:
	case <-time.After(20 * time.Second):
		t.Fatal("the gateway did not look at the request")
	}
	between()
	_, _ = io.WriteString(connection, body[len(body)-1:])
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode
}

// A request begun while remote control was on, its body held back, isn't sent
// once it is off. Nor is one of a visit that has ended.
func TestRemoteControlOffRefusesARequestAlreadyBegun(t *testing.T) {
	for name, after := range map[string]model.RemoteAccess{"off": model.RemoteOffered, "stopped": model.RemoteNone} {
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
		defer upstream.Close()
		var access atomic.Int64
		access.Store(int64(model.RemoteOn))
		begun, once := make(chan struct{}), sync.Once{}
		server := remoteGateway(t, func() model.RemoteAccess {
			defer once.Do(func() { close(begun) })
			return model.RemoteAccess(access.Load())
		}, modelauth.Workload{}, upstream.URL, io.Discard)
		status := heldRequest(t, server, "POST /v1/code/sessions", remoteCreate, begun, func() { access.Store(int64(after)) })
		if status != http.StatusForbidden || calls.Load() != 0 {
			t.Errorf("%s: answered %d, %d requests reached the vendor", name, status, calls.Load())
		}
	}
}

// A download and an answer that the vendor is slow to give end soon after
// what they need is gone: the switch or the account permission.
func TestRemoteControlOffCutsWhatIsUnderWay(t *testing.T) {
	for _, c := range []struct {
		name, request   string
		streams, denied bool
	}{
		{"a download, switched off", "GET " + remoteFile, true, false},
		{"a download, permission denied", "GET " + remoteFile, true, true},
		{"a slow answer, switched off", "GET " + remoteSession, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			reached, ended := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.streams {
					_, _ = io.WriteString(w, "first")
					_ = http.NewResponseController(w).Flush()
				}
				close(reached)
				<-r.Context().Done()
				close(ended)
			}))
			defer upstream.Close()
			var on, allowed atomic.Bool
			on.Store(true)
			allowed.Store(true)
			server := accountGateway(t, func() model.RemoteAccess {
				if on.Load() {
					return model.RemoteOn
				}
				return model.RemoteOffered
			}, allowed.Load, modelauth.Workload{}, upstream.URL, io.Discard)
			go func() {
				<-reached
				on.Store(c.denied)
				allowed.Store(!c.denied)
			}()
			r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+strings.TrimPrefix(c.request, "GET "), nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 10 * time.Second}
			if response, err := client.Do(r); err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			select {
			case <-ended:
			case <-time.After(time.Second):
				t.Fatal("the vendor's answer went on")
			}
			if c.denied != on.Load() {
				t.Fatal("the request ended before anything changed")
			}
		})
	}
}

// The vendor gets the headers that the pinned client sends and no other: one
// could change the request's method, its organisation or the part of a file.
func TestRemoteControlSendsOnlyKnownHeaders(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer upstream.Close()
	server := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	const organization = "X-Organization-Uuid"
	known := []string{"Authorization", "Content-Type", "Accept", "User-Agent", "Anthropic-Version", "Anthropic-Beta",
		"Anthropic-Client-Platform", "Anthropic-Client-Version", "X-Ccr-Upload-Attempt"}
	strange := []string{"X-Http-Method-Override", "X-Environment-Id", "Range", "Cookie", "X-Api-Key", "X-Forwarded-For", "X-Strange"}
	for _, request := range []string{"POST /v1/code/sessions", "GET " + remoteFile, "POST /v1/sessions/session_01Fixture/archive"} {
		method, path, _ := strings.Cut(request, " ")
		r, err := http.NewRequest(method, server.URL+path, strings.NewReader(remoteBody(request)))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range append(append([]string{organization}, known...), strange...) {
			r.Header.Set(name, "fixture "+name)
		}
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s answered %d", request, response.StatusCode)
		}
		for _, name := range known {
			if got.Get(name) != "fixture "+name {
				t.Errorf("%s: the vendor got %s %q", request, name, got.Get(name))
			}
		}
		for _, name := range strange {
			if got.Get(name) != "" {
				t.Errorf("%s: the vendor got %s", request, name)
			}
		}
		// The client names the organisation only where it archives.
		if sent := got.Get(organization) != ""; sent != strings.HasSuffix(path, "/archive") {
			t.Errorf("%s: the organisation was sent: %t", request, sent)
		}
	}
}

// An agent can hold another account's token. Nothing it sends under that one
// may carry the person's own sign-in, though both belong to one vendor.
func TestRemoteControlNeverSendsAKnownSignInUnderAnother(t *testing.T) {
	const person, other = "sk-ant-oat01-the-persons-own-sign-in", "sk-ant-oat01-somebody-elses-sign-in"
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer upstream.Close()
	inner := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	guard := gateway.NewLeakGuard(gateway.Dispatcher{model.AnthropicAuthority: {Admission: gateway.AdmitSelected,
		ProviderCredential: model.ProviderAnthropic, Handler: inner.Config.Handler}}, nil)
	send := func(request, body, token, agent string) *httptest.ResponseRecorder {
		method, path, _ := strings.Cut(request, " ")
		r := httptest.NewRequest(method, "https://"+model.AnthropicAuthority+path, strings.NewReader(body))
		r = r.WithContext(gateway.WithIdentity(r.Context(), testExecutionGrant()))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("User-Agent", agent)
		response := httptest.NewRecorder()
		guard.ServeHTTP(response, r)
		return response
	}
	const agent = "claude-code/2.1.348"
	events := "POST " + remoteWorker + "/events"
	report := func(text string) string { return `{"worker_epoch":1,"events":[{"payload":{"text":"` + text + `"}}]}` }
	if code := send("GET "+remoteSession, "", person, agent).Code; code != http.StatusOK {
		t.Fatalf("the person's own request answered %d", code)
	}
	if code := send(events, report("plain"), other, agent).Code; code != http.StatusOK {
		t.Fatalf("an ordinary report answered %d", code)
	}
	served := calls
	for name, response := range map[string]*httptest.ResponseRecorder{
		"a body":       send(events, report("x "+person+" y"), other, agent),
		"its own body": send(events, report(person), person, agent),
		"a title":      send("POST /v1/code/sessions", strings.Replace(remoteCreate, "fixture 0a7c5e1e", person, 1), other, agent),
		"a query":      send("GET "+remoteWorker+"/events/stream?worker_capabilities="+person, "", other, agent),
		"a header":     send("GET "+remoteSession, "", other, "agent/"+person),
	} {
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "provider credential") ||
			strings.Contains(response.Body.String(), person) {
			t.Errorf("%s answered %d %s", name, response.Code, response.Body)
		}
	}
	if calls != served {
		t.Errorf("%d requests with the sign-in reached the vendor", calls-served)
	}
}

// The policy's bound on one model call bounds the stream of prompts too.
func TestRemoteControlStreamKeepsThePolicysDeadline(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(6 * time.Second):
		}
	}))
	defer upstream.Close()
	seconds := int32(1)
	inner := remoteGateway(t, func() model.RemoteAccess { return model.RemoteOn }, modelauth.Workload{}, upstream.URL, io.Discard)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant := testExecutionGrant()
		grant.Policy.Spec.MaxModelCallSeconds = &seconds
		inner.Config.Handler.ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), grant)))
	}))
	defer server.Close()
	started := time.Now()
	response := remoteCall(t, server, "GET "+remoteWorker+"/events/stream", "")
	_, _ = io.Copy(io.Discard, response.Body)
	if waited := time.Since(started); waited > 4*time.Second {
		t.Fatalf("the stream lasted %s", waited)
	}
}

// The audit log says why a request ended before its answer. The agent giving
// up on a slow vendor isn't remote control being switched off.
func TestRemoteControlRecordsWhyARequestEnded(t *testing.T) {
	const gaveUp, off = "the agent gave up on this request or its connection ended", "remote control was switched off"
	for _, c := range []struct {
		name, reason, outcome, not string
		leaves                     bool
	}{
		{"the agent gives up", gaveUp, `"outcome":"cancelled"`, off, true},
		{"switched off", off, `"outcome":"refused_policy"`, gaveUp, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			var on atomic.Bool
			on.Store(true)
			upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if c.leaves {
					leave()
				} else {
					on.Store(false)
				}
				<-r.Context().Done()
			}))
			defer upstream.Close()
			recorded := make(chan string, 1)
			server := remoteGateway(t, func() model.RemoteAccess {
				if on.Load() {
					return model.RemoteOn
				}
				return model.RemoteOffered
			}, modelauth.Workload{}, upstream.URL, writerFunc(func(p []byte) (int, error) {
				recorded <- string(p)
				return len(p), nil
			}))
			r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+remoteSession, nil)
			if err != nil {
				t.Fatal(err)
			}
			if response, err := http.DefaultClient.Do(r); err == nil {
				_ = response.Body.Close()
			}
			select {
			case line := <-recorded:
				if !strings.Contains(line, c.reason) || !strings.Contains(line, c.outcome) || strings.Contains(line, c.not) {
					t.Fatalf("recorded %s", line)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("nothing was recorded")
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
