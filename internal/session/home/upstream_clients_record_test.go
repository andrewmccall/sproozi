package home

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpgateway "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	gatewaydocker "github.com/andrewmccall/sproozi/internal/gateway/docker"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/pki"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

var updateRecords = flag.Bool("update-records", false,
	"rewrite testdata/upstream_clients.txt from the current code")

// upstreamClientsRecord holds the settings of every outgoing HTTP client the
// local gateway builds, one line each, named as the design inventory names
// them (docs/impl/2026-11-25-gateway-proxy/design.md, table 1b). Keep it
// byte-identical; regenerate it with -update-records only for a change that
// means to alter a client, and show the difference in that change.
//
// H6, the serving certificate's self-probe (certificates.go), is a raw
// tls.DialWithDialer, not an HTTP client, and has no row.
const upstreamClientsRecord = "testdata/upstream_clients.txt"

// TestUpstreamClientsAreRecorded builds each outgoing client as the service
// does: provider for the model client, with and without
// gateway.providerCAFile; nativeServices for the GitHub and Kubernetes
// clients; the refresh client providerAuth builds; and the MCP handler's
// transport from the MCPClient openStack leaves unset. The MCP row is the
// handler's transport: Handler.connect wraps it in a client per connection,
// which the record cannot reach.
func TestUpstreamClientsAreRecorded(t *testing.T) {
	lines := upstreamtest.Record(t, func(t *testing.T) []upstreamtest.Client {
		dir := testutil.PrivateDir(t)
		write := func(name string, data []byte) string {
			path := filepath.Join(dir, name)
			if err := testutil.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		ca, err := pki.NewCA("upstream record", time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		caFile := write("ca.pem", ca.Certificate)
		gateway := GatewayConfig{ProviderURL: "https://api.openai.com", ProviderTokenFile: write("provider-token", []byte("key"))}
		model, err := provider(gateway, harness.NativeCodex)
		if err != nil {
			t.Fatal(err)
		}
		gateway.ProviderCAFile = caFile
		modelWithCA, err := provider(gateway, harness.NativeCodex)
		if err != nil {
			t.Fatal(err)
		}
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		keyFile := write("github.pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key)}))
		var c Config
		c.Gateway.GitHub = &GitHubConfig{AppID: 1, InstallationID: 2, PrivateKeyFile: keyFile}
		c.Gateway.Kubernetes = &KubernetesConfig{UpstreamURL: "https://kubernetes.example:6443",
			TokenFile: write("kube-token", []byte("kube-token")), CAFile: caFile}
		target := gatewaydocker.GatewayConfig{Certificates: map[string]tls.Certificate{}}
		if err := nativeServices(c, tls.Certificate{}, &target); err != nil {
			t.Fatal(err)
		}
		mcp := mcpgateway.NewHandler(mcpgateway.HandlerConfig{HTTPClient: target.MCPClient})
		return []upstreamtest.Client{
			{Name: "H1-model", Client: model.HTTPClient},
			{Name: "H1-model-provider-ca", Client: modelWithCA.HTTPClient},
			{Name: "H2-github", Client: target.GitHub.HTTPClient},
			{Name: "H3-kubernetes", Client: target.Kubernetes.Client},
			{Name: "H4-refresh", Client: modelauth.NewRefreshClient()},
			{Name: "H5-mcp", Transport: upstreamtest.RoundTripperField(t, mcp, "transport")},
		}
	})
	compareRecorded(t, upstreamClientsRecord, lines)
}

// compareRecorded compares lines with the recorded file, or rewrites it under
// -update-records.
func compareRecorded(t *testing.T, file string, lines []string) {
	t.Helper()
	got := strings.Join(lines, "\n") + "\n"
	if *updateRecords {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Fatalf("outgoing clients changed; if meant, rerun with -update-records and show the diff:\n got:\n%s\nwant:\n%s",
			got, want)
	}
}
