package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	authentication "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	mcpgateway "github.com/andrewmccall/sproozi/internal/endpoints/mcp"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/modelauth"
	"github.com/andrewmccall/sproozi/internal/pki"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// upstreamClientsRecord holds the settings of every outgoing client the
// gateway builds, one line each, named as the design inventory names them
// (docs/impl/2026-11-25-gateway-proxy/design.md, table 1a). Keep it
// byte-identical; regenerate it with -update-records only for a change that
// means to alter a client, and show the difference in that change.
const upstreamClientsRecord = "testdata/upstream_clients.txt"

// TestUpstreamClientsAreRecorded builds each outgoing client as main does
// and compares its settings with the record. The proxy field is what the
// client's Proxy function answers for an https:// request in a process whose
// HTTPS_PROXY is set (upstreamtest.Record).
//
// The MCP row is the handler's transport: Handler.connect wraps it in a
// client per connection, which the record cannot reach. The control-plane
// rows (K7-K9) are built from an in-cluster style rest.Config, as
// ctrl.GetConfig returns one in the Pod: main builds one shared client with
// upstream.NewControlPlaneClient and gives it to all three; K7 is the
// TokenReview clientset's client, read back from the clientset.
func TestUpstreamClientsAreRecorded(t *testing.T) {
	lines := upstreamtest.Record(t, func(t *testing.T) []upstreamtest.Client {
		config := inClusterStyleConfig(t)
		kube, _, err := newKubernetesUpstreamClient(config)
		if err != nil {
			t.Fatal(err)
		}
		controlPlane, err := upstream.NewControlPlaneClient(config)
		if err != nil {
			t.Fatal(err)
		}
		clientset, err := authentication.NewForConfigAndClient(config, controlPlane)
		if err != nil {
			t.Fatal(err)
		}
		tokenReview := clientset.AuthenticationV1().RESTClient().(*rest.RESTClient).Client
		// main passes gatewayDeps.mcp, which it never sets.
		var deps gatewayDeps
		mcp := mcpgateway.NewHandler(mcpgateway.HandlerConfig{HTTPClient: deps.mcp})
		return []upstreamtest.Client{
			{Name: "K1-model", Client: newModelClient()},
			{Name: "K2-upstream", Client: newUpstreamClient(upstream.CallTimeout)},
			{Name: "K3-key-check", Client: newUpstreamClient(time.Minute)},
			{Name: "K4-refresh", Client: modelauth.NewRefreshClient()},
			{Name: "K5-mcp", Transport: upstreamtest.RoundTripperField(t, mcp, "transport")},
			{Name: "K6-kubernetes", Client: kube},
			{Name: "K7-tokenreview", Client: tokenReview},
			{Name: "K8-runtime-client", Client: controlPlane},
			{Name: "K9-authority-cache", Client: controlPlane},
		}
	})
	compareRecorded(t, upstreamClientsRecord, lines)
}

// inClusterStyleConfig is the rest.Config rest.InClusterConfig returns: an
// IP host, the ServiceAccount token and its file, and the cluster CA file.
func inClusterStyleConfig(t *testing.T) *rest.Config {
	t.Helper()
	dir := testutil.PrivateDir(t)
	ca, err := pki.NewCA("upstream record", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	caFile, tokenFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	if err := os.WriteFile(caFile, ca.Certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("service-account-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &rest.Config{Host: "https://10.96.0.1:443", BearerToken: "service-account-token",
		BearerTokenFile: tokenFile, TLSClientConfig: rest.TLSClientConfig{CAFile: caFile}}
}
