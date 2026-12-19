package packages_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/endpoints/packages"
	"github.com/andrewmccall/sproozi/internal/gateway"
)

const (
	idnaWheel     = "idna-3.10-py3-none-any.whl"
	idnaDigest    = "946d195a0d259cbba61165e88e65941f16e9b36ea6ddb97f00452bae8b1287d3"
	idnaWheelLink = "https://files.pythonhosted.org/packages/76/c6/c88e154df9c4e1a2a66ccf0005a88dfb2650c1dffb6f5ce603dfbd452ce3/" +
		idnaWheel + "#sha256=" + idnaDigest
)

// idnaIndex has the head and three of the 79 anchors of
// https://pypi.org/simple/idna/ as served on 2026-12-19: an older wheel, the
// locked wheel and its source distribution.
const idnaIndex = `<!DOCTYPE html>
<html>
  <head>
    <meta name="pypi:repository-version" content="1.4">
<meta name="pypi:project-status" content="active">    <title>Links for idna</title>
  </head>
  <body>
    <h1>Links for idna</h1>
<a href="https://files.pythonhosted.org/packages/6d/15/61933d1999bc5ad8cad612d67f02fa5b16a423076ea0816e39c2e797af12/idna-3.9-py3-none-any.whl#sha256=69297d5da0cc9281c77efffb4e730254dd45943f45bbfb461de5991713989b1e" data-requires-python="&gt;=3.6">idna-3.9-py3-none-any.whl</a><br />
<a href="` + idnaWheelLink + `" data-requires-python="&gt;=3.6" data-dist-info-metadata="sha256=5114796720df4353c2106864628a23a9f8b645ad2d6aedbefa58701b85d27e32" data-core-metadata="sha256=5114796720df4353c2106864628a23a9f8b645ad2d6aedbefa58701b85d27e32">idna-3.10-py3-none-any.whl</a><br />
<a href="https://files.pythonhosted.org/packages/f1/70/7703c29685631f5a7590aa73f1f1d3fa9a380e654b86af429e0934a32f7d/idna-3.10.tar.gz#sha256=12f65c9b470abda6dc35cf8e63cc574b1c52b11df2c86030af0ac09b01b13ea9" data-requires-python="&gt;=3.6">idna-3.10.tar.gz</a><br />
</body>
</html>
`

// A real project's page lists every file of every release. The sandbox gets a
// page with the locked wheel alone, under headers that describe that page and
// not the registry's.
func TestRealProjectIndexIsServedWithOnlyTheLockedWheel(t *testing.T) {
	events := &recordedEvents{}
	handler := &packages.Handler{Config: packages.HandlerConfig{AuditLogger: events,
		HTTPClient: &http.Client{Transport: recordTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://pypi.org/simple/idna/" || r.Header.Get("Accept") != "text/html" {
				t.Errorf("unexpected upstream request %s, Accept %q", r.URL, r.Header.Get("Accept"))
			}
			return recordResponse(r, http.StatusOK, http.Header{
				headerContentType: {"text/html"},
				"Content-Length":  {strconv.Itoa(len(idnaIndex))},
				"Etag":            {`"Cryw9CpxG2ksRAp4TDt0tg"`},
				"Cache-Control":   {"max-age=600, public"},
				"Accept-Ranges":   {"bytes"},
				"Vary":            {"Accept-Encoding, Accept"},
			}, idnaIndex), nil
		})}}}
	grant := &gateway.ExecutionGrant{
		Execution:    gateway.Reference{Backend: gateway.BackendKubernetes, Name: "run", UID: "run-uid"},
		Capabilities: []api.CapabilityKind{api.CapabilityPackagesInstall},
		Policy: gateway.PolicySnapshot{Name: "p", Spec: api.AgentPolicySpec{
			AllowedCapabilities: []api.CapabilityKind{api.CapabilityPackagesInstall},
			PackagesInstall: api.PackagesInstallScope{
				Ecosystems: []api.PackageEcosystem{api.PackageEcosystemPyPI}, MaxDownloadBytes: 52428800,
				Artifacts: []api.PackageArtifact{{Name: "idna", Version: "3.10", Filename: idnaWheel, SHA256: idnaDigest}},
			}}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Scheme, r.URL.Host = "https", "pypi.org"
		handler.ServeHTTP(w, r.WithContext(gateway.WithIdentity(r.Context(), grant)))
	}))
	defer server.Close()
	response, err := server.Client().Get(server.URL + "/simple/idna/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("index of a locked project = %d %q, %v", response.StatusCode, body, err)
	}
	page := string(body)
	if want := `<a href="` + idnaWheelLink + `" data-requires-python="&gt;=3.6">` + idnaWheel + `</a>`; strings.Count(page, "<a ") != 1 || !strings.Contains(page, want) {
		t.Errorf("served page = %s\nwant the one link %s", page, want)
	}
	if response.ContentLength != int64(len(body)) || response.Header.Get(headerContentType) != "text/html; charset=utf-8" {
		t.Errorf("served headers = %v for %d bytes", response.Header, len(body))
	}
	for _, name := range []string{"Etag", "Cache-Control", "Accept-Ranges", "Vary"} {
		if value := response.Header.Get(name); value != "" {
			t.Errorf("registry's %s %q was relayed with another page", name, value)
		}
	}
	if recorded := events.taken(); len(recorded) != 1 || !recorded[0].Allowed || recorded[0].Outcome != audit.Served {
		t.Errorf("audit = %+v, want one served request", recorded)
	}
}
