package docker_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455's handshake.
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/session"
)

const (
	relayHost    = "chatgpt.com"
	relayPath    = "/backend-api/wham/remote/control/server"
	relayToken   = "fixture-relay-token"
	relayPrompt  = "fixture phone prompt"
	relaySession = "fixture-relay-host"
	// relayName is the host name of a session named repository 0a7c5e1e.
	relayName         = "repository-0a7c5e1e"
	relayInstallation = "0b0d5f0e-6f0b-4f3e-9a51-6c1f6f1f7a11"
)

// lockedBuffer holds an audit stream that requests write at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// relayGateway is the local gateway of a Codex that signed in itself, with a
// vendor that answers the relay's WebSocket as answer says.
type relayGateway struct {
	*fixture
	proxy, token string
	roots        *x509.CertPool
	logs         lockedBuffer
	mu           sync.Mutex
	answer       string
	seen         []*http.Request
	// unreachable makes every dial to the vendor fail.
	unreachable atomic.Bool
	// ended receives what the vendor read once its relay closed.
	ended chan string
}

func newRelayGateway(t *testing.T, maxCall time.Duration, configure ...func(*gatewaydocker.Config)) *relayGateway {
	t.Helper()
	g := &relayGateway{fixture: newOwner(t), ended: make(chan string, 8)}
	g.launch.RemoteName = "repository 0a7c5e1e"
	if err := g.owner.Close(); err != nil {
		t.Fatal(err)
	}
	g.config.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: 1}
	g.launch.Allowances[modelCapability] = session.Allowance{Units: session.Limit{Bounded: true, Value: 1}}
	for _, change := range configure {
		change(&g.config)
	}
	var err error
	if g.owner, err = gatewaydocker.Open(g.config); err != nil {
		t.Fatal(err)
	}
	g.token = g.initialized(t)
	if err = g.owner.Activate(t.Context(), g.launch, g.instance); err != nil {
		t.Fatal(err)
	}
	vendor := httptest.NewTLSServer(http.HandlerFunc(g.vendor))
	t.Cleanup(vendor.Close)
	client := &http.Client{Transport: &http.Transport{DialTLSContext: func(ctx context.Context, _, target string) (net.Conn, error) {
		if target != relayHost+":443" {
			return nil, fmt.Errorf("the gateway dialled %s", target)
		}
		if g.unreachable.Load() {
			return nil, errors.New("fixture: unreachable")
		}
		return (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}). //nolint:gosec // in-process fake
															DialContext(ctx, "tcp", vendor.Listener.Addr().String())
	}}}
	certificate := inspectionCertificate(t)
	proxy, err := gatewaydocker.NewGateway(g.owner, gatewaydocker.GatewayConfig{Harness: harness.NativeCodex,
		Certificates: map[string]tls.Certificate{modelHostname: certificate, relayHost: certificate, controlHost: certificate},
		MCPAuthority: controlAuthority, AuditLogger: audit.NewLogger(&g.logs), MaxModelCall: maxCall,
		Model: modelgateway.HandlerConfig{UpstreamURL: "https://" + modelHostname, ProviderAuth: modelauth.Workload{}, HTTPClient: client}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	g.roots = x509.NewCertPool()
	g.roots.AddCert(leaf)
	g.proxy = server.Listener.Addr().String()
	return g
}

func (g *relayGateway) vendor(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	answer := g.answer
	g.seen = append(g.seen, r.Clone(context.Background()))
	g.mu.Unlock()
	switch answer {
	case "refused":
		http.Error(w, "Remote app server not found", http.StatusNotFound)
		return
	case "not upgraded":
		_, _ = io.WriteString(w, "hello")
		return
	case "redirected":
		http.Redirect(w, r, "https://"+relayHost+"/backend-api/other", http.StatusTemporaryRedirect)
		return
	case "lost":
		// The vendor did what was asked, and its answer never arrived.
		panic(http.ErrAbortHandler)
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // as above.
	accept := base64.StdEncoding.EncodeToString(sum[:])
	if answer == "wrong accept" {
		accept = "AAAAAAAAAAAAAAAAAAAAAAAAAAA="
	}
	connection, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = connection.Close() }()
	_, _ = fmt.Fprintf(connection, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: %s\r\nSet-Cookie: vendor\r\n\r\n", accept)
	var read bytes.Buffer
	_, _ = io.Copy(io.MultiWriter(connection, &read), buffered)
	g.ended <- read.String()
}

func (g *relayGateway) answers(answer string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answer, g.seen = answer, nil
}

func (g *relayGateway) reached() []*http.Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.seen)
}

func (g *relayGateway) set(t *testing.T, on bool) {
	t.Helper()
	if err := g.owner.SetRemote(t.Context(), g.launch, g.instance, on); err != nil {
		t.Fatal(err)
	}
}

func installationHeader(id string) string { return "X-Codex-Installation-Id: " + id + "\r\n" }

func nameHeader(name string) string {
	return "X-Codex-Name: " + base64.StdEncoding.EncodeToString([]byte(name)) + "\r\n"
}

func upgradeTo(host, path string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nConnection: Upgrade, X-Private\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nX-Private: hop\r\n" +
		"Authorization: Bearer " + relayToken + "\r\nProxy-Authorization: Basic c2VjcmV0\r\nCookie: browser\r\n" +
		"X-Codex-Server-Id: " + relaySession + "\r\nX-Codex-Protocol-Version: 3\r\n" + installationHeader(relayInstallation) +
		nameHeader(relayName) + "X-Codex-Role: controller\r\n\r\n"
}

// send writes raw inside a new inspected connection to host.
func (g *relayGateway) send(t *testing.T, host, raw string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	plain, err := net.Dial("tcp", g.proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	_ = plain.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = fmt.Fprintf(plain, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\nProxy-Authorization: Basic %s\r\n\r\n", host, host,
		base64.StdEncoding.EncodeToString([]byte("sproozi:"+g.token)))
	response, err := http.ReadResponse(bufio.NewReader(plain), nil)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT answered %v: %v", response, err)
	}
	inner := tls.Client(plain, &tls.Config{ServerName: host, RootCAs: g.roots, MinVersion: tls.VersionTLS12})
	if _, err = io.WriteString(inner, raw); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(inner)
	if response, err = http.ReadResponse(reader, nil); err != nil {
		return inner, reader, nil
	}
	return inner, reader, response
}

// open opens the relay and passes a prompt through it.
func (g *relayGateway) open(t *testing.T) *bufio.Reader {
	t.Helper()
	connection, reader, response := g.send(t, relayHost, upgradeTo(relayHost, relayPath))
	if response == nil || response.StatusCode != http.StatusSwitchingProtocols ||
		response.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || response.Header.Get("Set-Cookie") != "" {
		t.Fatalf("the relay answered %+v", response)
	}
	_, _ = io.WriteString(connection, relayPrompt)
	got := make([]byte, len(relayPrompt))
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != relayPrompt {
		t.Fatalf("the relay passed %q: %v", got, err)
	}
	return reader
}

// cut expects both sides of an open relay to end within the time a stop
// waits for a last prompt.
func (g *relayGateway) cut(t *testing.T, reader *bufio.Reader, within time.Duration) {
	t.Helper()
	started := time.Now()
	rest, _ := io.ReadAll(reader)
	if waited := time.Since(started); waited >= within || len(rest) != 0 {
		t.Fatalf("the relay stayed open for %s and carried %q", waited, rest)
	}
	select {
	case <-g.ended:
	case <-time.After(within):
		t.Fatal("the vendor's side stayed open")
	}
}

func TestRelayIsServedOnlyWhileRemoteControlIsOn(t *testing.T) {
	g := newRelayGateway(t, 0)
	if _, _, response := g.send(t, relayHost, upgradeTo(relayHost, relayPath)); response == nil ||
		response.StatusCode != http.StatusForbidden || len(g.reached()) != 0 {
		t.Fatalf("before the switch: %+v, vendor saw %d", response, len(g.reached()))
	}
	g.set(t, true)
	reader := g.open(t)
	sent := g.reached()[0]
	if sent.Host != relayHost || sent.URL.RequestURI() != relayPath || sent.Header.Get("Authorization") != "Bearer "+relayToken ||
		sent.Header.Get("X-Codex-Server-Id") != relaySession {
		t.Errorf("the vendor was sent %s %s %v", sent.Host, sent.URL, sent.Header)
	}
	for _, name := range []string{"Proxy-Authorization", "Cookie", "X-Private", "X-Codex-Role"} {
		if sent.Header.Get(name) != "" {
			t.Errorf("the vendor was sent %s", name)
		}
	}
	// Every other upgrade stays refused in the same session, the model's
	// WebSocket among them.
	g.answers("")
	for _, target := range [][2]string{{relayHost, "/backend-api/codex/responses"}, {modelHostname, "/v1/responses"},
		{relayHost, relayPath + "?x=1"}, {relayHost, relayPath + "/"}, {relayHost, relayPath + "/enroll"},
		{relayHost, "/backend-api/wham/remote/control/%73erver"}, {modelHostname, relayPath}} {
		if _, _, response := g.send(t, target[0], upgradeTo(target[0], target[1])); response == nil ||
			response.StatusCode != http.StatusForbidden {
			t.Errorf("%s%s answered %+v", target[0], target[1], response)
		}
	}
	for name, change := range map[string][3]string{
		"another protocol": {"Upgrade: websocket", "Upgrade: h2c"},
		"two protocols":    {"Upgrade: websocket", "Upgrade: websocket\r\nUpgrade: h2c"},
		"a POST":           {"GET ", "POST "},
		"a body":           {"X-Private: hop", "X-Private: hop\r\nContent-Length: 5", "hello"},
		"a chunked body":   {"X-Private: hop", "X-Private: hop\r\nTransfer-Encoding: chunked", "0\r\n\r\n"},
		"no key":           {"Sec-WebSocket-Key", "X-Key"},
		// Only as the session's own device, in the protocol Codex speaks.
		"another name":        {nameHeader(relayName), nameHeader("Persons-Mac")},
		"no name":             {nameHeader(relayName), ""},
		"two names":           {nameHeader(relayName), nameHeader(relayName) + nameHeader("Persons-Mac")},
		"a name in clear":     {nameHeader(relayName), "X-Codex-Name: " + relayName + "\r\n"},
		"another version":     {"Protocol-Version: 3", "Protocol-Version: 4"},
		"no device":           {"X-Codex-Server-Id", "X-Other"},
		"two devices":         {"X-Codex-Server-Id", "X-Codex-Server-Id: other\r\nX-Codex-Server-Id"},
		"a bad installation":  {relayInstallation, "x"},
		"no credential":       {"\r\nAuthorization", "\r\nX-Authorization"},
		"another credential":  {"Authorization: Bearer", "Authorization: Basic"},
		"a long device":       {relaySession, strings.Repeat("a", 300)},
		"a sign-in elsewhere": {"X-Private: hop", "X-Codex-Subscribe-Cursor: " + relayToken},
		"a long subscription": {"X-Private: hop", "X-Codex-Subscribe-Cursor: " + strings.Repeat("a", 600)},
	} {
		raw := strings.Replace(upgradeTo(relayHost, relayPath), change[0], change[1], 1) + change[2]
		connection, _, response := g.send(t, relayHost, raw)
		_ = connection.Close()
		if response == nil || response.StatusCode < 400 {
			t.Errorf("%s answered %+v", name, response)
		}
	}
	if len(g.reached()) != 0 {
		t.Errorf("%d refused upgrades reached the vendor", len(g.reached()))
	}
	g.set(t, false)
	g.cut(t, reader, 2*time.Second)
	if _, _, response := g.send(t, relayHost, upgradeTo(relayHost, relayPath)); response == nil ||
		response.StatusCode != http.StatusForbidden {
		t.Fatalf("after the switch: %+v", response)
	}
	logs := g.logs.String()
	if !strings.Contains(logs, "GET "+relayPath) {
		t.Error("the relay is not in the audit stream")
	}
	for _, private := range []string{relayToken, relayPrompt, relaySession} {
		if strings.Contains(logs, private) {
			t.Errorf("the audit stream holds %q", private)
		}
	}
}

func TestRelayEndsWithTheVisit(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.set(t, true)
	reader := g.open(t)
	if err := g.owner.Revoke(t.Context(), g.launch, g.instance); err != nil {
		t.Fatal(err)
	}
	g.cut(t, reader, 2*time.Second)
}

// The relay lasts as long as a model call may, and opens again after.
func TestRelayLifetimeIsBounded(t *testing.T) {
	g := newRelayGateway(t, time.Second)
	g.set(t, true)
	for range 2 {
		g.cut(t, g.open(t), 3*time.Second)
	}
}

// The policy can lower that.
func TestRelayKeepsThePolicysDeadline(t *testing.T) {
	seconds := int32(1)
	g := newRelayGateway(t, 0, func(c *gatewaydocker.Config) { c.Policy.Spec.MaxModelCallSeconds = &seconds })
	g.set(t, true)
	g.cut(t, g.open(t), 3*time.Second)
}

// An upgrade the vendor refuses or answers wrongly is never answered 101, and
// what the harness sent after it is never read as a request.
func TestRelayThatDoesNotOpenEndsTheConnection(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.set(t, true)
	hidden := "POST /backend-api/wham/remote/control/server/enroll HTTP/1.1\r\nHost: " + relayHost + "\r\nContent-Length: 0\r\n\r\n"
	for answer, want := range map[string]int{"refused": http.StatusNotFound, "not upgraded": http.StatusBadGateway,
		"redirected": http.StatusBadGateway, "wrong accept": http.StatusBadGateway, "": 0} {
		t.Run(answer, func(t *testing.T) {
			g.answers(answer)
			_, reader, response := g.send(t, relayHost, upgradeTo(relayHost, relayPath)+hidden)
			if want == 0 {
				// The vendor agreed, but the harness had already sent more.
				if response != nil {
					t.Fatalf("answered %+v", response)
				}
			} else {
				if response == nil || response.StatusCode != want {
					t.Fatalf("answered %+v, want %d", response, want)
				}
				_, _ = io.Copy(io.Discard, response.Body)
			}
			if rest, _ := io.ReadAll(reader); len(rest) != 0 {
				t.Errorf("the connection went on: %q", rest)
			}
			if reached := g.reached(); len(reached) != 1 || reached[0].URL.Path != relayPath {
				t.Errorf("the vendor saw %d requests", len(reached))
			}
		})
	}
}

// relayBodies are the recorded bodies of the requests Codex makes beside the
// relay.
var relayBodies = map[string]string{
	"/enroll": `{"name":"` + relayName + `","os":"linux","arch":"aarch64","app_server_version":"0.178.0","installation_id":"` +
		relayInstallation + `"}`,
	"/refresh":     `{"server_id":"` + relaySession + `","installation_id":"` + relayInstallation + `"}`,
	"/pair":        `{"manual_code":true}`,
	"/pair/status": `{"manual_pairing_code":"FIXT-CODE"}`,
}

// post makes a remote-control request, with more headers, and returns its
// status.
func (g *relayGateway) post(t *testing.T, path, more, body string) int {
	t.Helper()
	connection, _, response := g.send(t, relayHost, "POST "+path+" HTTP/1.1\r\nHost: "+relayHost+"\r\nAuthorization: Bearer "+relayToken+
		"\r\nContent-Type: application/json\r\n"+more+"Content-Length: "+fmt.Sprint(len(body))+"\r\n\r\n"+body)
	_ = connection.Close()
	if response == nil {
		return 0
	}
	return response.StatusCode
}

// Beside the relay Codex enrols its host and makes pairing codes. Their
// answers hold secrets, which the audit stream never has.
func TestCodexRemoteControlRequestsFollowTheSwitch(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.answers("not upgraded")
	own := installationHeader(relayInstallation)
	for _, on := range []bool{false, true, false} {
		g.set(t, on)
		for path, body := range relayBodies {
			if served := g.post(t, relayPath+path, own, body) == http.StatusOK; served != on {
				t.Errorf("on %v: %s served %v", on, path, served)
			}
		}
	}
	if len(g.reached()) != len(relayBodies) {
		t.Errorf("%d requests reached the vendor", len(g.reached()))
	}
	g.set(t, true)
	g.answers("not upgraded")
	// What manages the account's other devices, its tasks and its
	// conversations isn't served, nor is another form of a served path.
	control := strings.TrimSuffix(relayPath, "/server")
	for _, path := range []string{relayPath, relayPath + "/revoke", relayPath + "/pair?x=1", relayPath + "/pair/status/",
		control + "/environments", control + "/environments/env/clients/phone",
		control + "/client", control + "/clients", control + "/client/enroll", "/backend-api/wham/tasks",
		"/backend-api/wham/environments", "/backend-api/conversations"} {
		for _, body := range relayBodies {
			for _, method := range []string{"GET", "POST", "DELETE", "PATCH"} {
				connection, _, response := g.send(t, relayHost, method+" "+path+" HTTP/1.1\r\nHost: "+relayHost+"\r\nAuthorization: Bearer "+
					relayToken+"\r\n"+own+"Content-Length: "+fmt.Sprint(len(body))+"\r\n\r\n"+body)
				_ = connection.Close()
				if response == nil || response.StatusCode < 400 {
					t.Errorf("%s %s answered %+v", method, path, response)
				}
			}
		}
	}
	if len(g.reached()) != 0 {
		t.Errorf("%d refused requests reached the vendor", len(g.reached()))
	}
	for _, private := range []string{relayToken, relayInstallation, relaySession, "x=1"} {
		if strings.Contains(g.logs.String(), private) {
			t.Errorf("the audit stream holds %q", private)
		}
	}
}

// An agent may make any request while remote control is on, so the gateway
// passes on only those Codex makes, for a device with the session's own name.
func TestCodexRemoteControlRequestsAreExact(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.set(t, true)
	g.answers("not upgraded")
	own, other := installationHeader(relayInstallation), "0b0d5f0e-6f0b-4f3e-9a51-6c1f6f1f7a12"
	for name, request := range map[string]struct{ path, headers, from, to string }{
		"another name":             {"/enroll", own, relayName, "Persons-Mac"},
		"another session's name":   {"/enroll", own, relayName, "repository-0a7c5e1f"},
		"no name":                  {"/enroll", own, `"name":"` + relayName + `",`, ""},
		"another system":           {"/enroll", own, "linux", "macos"},
		"another architecture":     {"/enroll", own, "aarch64", "arm"},
		"a long version":           {"/enroll", own, "0.178.0", strings.Repeat("1", 64)},
		"another field":            {"/enroll", own, `"os"`, `"role":"controller","os"`},
		"another installation":     {"/enroll", own, relayInstallation, other},
		"a bad installation":       {"/enroll", installationHeader("x"), relayInstallation, "x"},
		"no installation header":   {"/enroll", "", "", ""},
		"two installation headers": {"/enroll", own + installationHeader(other), "", ""},
		"a second value":           {"/enroll", own, "}", "}{}"},
		"a list":                   {"/enroll", own, "{", "[{"},
		"a long body":              {"/enroll", own, "{", "{" + strings.Repeat(" ", 8<<10)},
		"refresh with a name":      {"/refresh", own, "{", `{"name":"` + relayName + `",`},
		"refresh of a long device": {"/refresh", own, relaySession, strings.Repeat("a", 300)},
		"refresh of no device":     {"/refresh", own, relaySession, ""},
		"refresh of another":       {"/refresh", own, relayInstallation, other},
		"pair for another device":  {"/pair", "", "{", `{"server_id":"other",`},
		"status of two codes":      {"/pair/status", "", "{", `{"pairing_code":"other",`},
		"status of no code":        {"/pair/status", "", `"manual_pairing_code":"FIXT-CODE"`, ""},
		"status of a device":       {"/pair/status", "", "{", `{"server_id":"other",`},
		"pair with nothing":        {"/pair", "", `"manual_code":true`, ""},
		"pair with text":           {"/pair", "", "true", `"true"`},
	} {
		body := strings.Replace(relayBodies[request.path], request.from, request.to, 1)
		if status := g.post(t, relayPath+request.path, request.headers, body); status != harness.RemoteUnknownStatus {
			t.Errorf("%s answered %d", name, status)
		}
	}
	if reached := g.reached(); len(reached) != 0 {
		t.Errorf("%d inexact requests reached the vendor", len(reached))
	}
	for path, body := range map[string]string{"/pair": `{"manual_code":false}`, "/pair/status": `{"pairing_code":"fixture"}`} {
		if status := g.post(t, relayPath+path, "", body); status != http.StatusOK {
			t.Errorf("%s with the app's code answered %d", path, status)
		}
	}
	g.answers("not upgraded")
	// What is passed on has only the headers Codex sends.
	if status := g.post(t, relayPath+"/enroll", own+"Originator: codex_cli_rs\r\nChatgpt-Account-Id: fixture-account\r\n"+
		"X-Codex-Role: controller\r\nX-Forwarded-For: 192.0.2.1\r\n", relayBodies["/enroll"]); status != http.StatusOK {
		t.Fatalf("Codex's own request answered %d", status)
	}
	sent := g.reached()[0].Header
	for name, want := range map[string]string{"Authorization": "Bearer " + relayToken, "Originator": "codex_cli_rs",
		"Chatgpt-Account-Id": "fixture-account", "X-Codex-Installation-Id": relayInstallation, "Content-Type": "application/json",
		"X-Codex-Role": "", "X-Forwarded-For": ""} {
		if sent.Get(name) != want {
			t.Errorf("the vendor was sent %s %q, want %q", name, sent.Get(name), want)
		}
	}
}

// An honest Codex enrols once a visit, so a session adds few devices to the
// account, however often the switch is used. A failed one doesn't count.
func TestCodexRemoteControlEnrolmentsAreLimited(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.set(t, true)
	enrol := func() int {
		return g.post(t, relayPath+"/enroll", installationHeader(relayInstallation), relayBodies["/enroll"])
	}
	g.answers("refused")
	for range 10 {
		if status := enrol(); status != http.StatusNotFound {
			t.Fatalf("a failed enrolment answered %d", status)
		}
	}
	g.answers("not upgraded")
	for i := range 8 {
		if status := enrol(); status != http.StatusOK {
			t.Fatalf("enrolment %d answered %d", i+1, status)
		}
	}
	g.set(t, false)
	g.set(t, true)
	if status := enrol(); status != http.StatusTooManyRequests || len(g.reached()) != 8 {
		t.Fatalf("a ninth enrolment answered %d, vendor saw %d", status, len(g.reached()))
	}
	if status := g.post(t, relayPath+"/refresh", installationHeader(relayInstallation), relayBodies["/refresh"]); status != http.StatusOK {
		t.Fatalf("a renewal after the limit answered %d", status)
	}
}

// Once the vendor has an enrolment, it counts, whether or not its answer
// arrives. One that never left the gateway doesn't.
func TestCodexRemoteControlEnrolmentsCountWithoutAnAnswer(t *testing.T) {
	g := newRelayGateway(t, 0)
	g.set(t, true)
	enrol := func() int {
		return g.post(t, relayPath+"/enroll", installationHeader(relayInstallation), relayBodies["/enroll"])
	}
	g.unreachable.Store(true)
	for range 10 {
		if status := enrol(); status != http.StatusBadGateway {
			t.Fatalf("an enrolment without a vendor answered %d", status)
		}
	}
	g.unreachable.Store(false)
	g.answers("lost")
	for i := range 8 {
		if status := enrol(); status != http.StatusBadGateway {
			t.Fatalf("enrolment %d answered %d", i+1, status)
		}
	}
	if status := enrol(); status != http.StatusTooManyRequests || len(g.reached()) != 8 {
		t.Fatalf("a ninth enrolment answered %d, vendor saw %d", status, len(g.reached()))
	}
}
