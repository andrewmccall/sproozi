package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	"github.com/andrewmccall/sproozi/internal/gateway/routetest"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream"
	"github.com/andrewmccall/sproozi/internal/gateway/upstream/upstreamtest"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// TestProxyCredentialsReachNoWorkloadRecordOrLog composes every route with
// the gateway's real outgoing clients and serves each route's request while
// HTTPS_PROXY names a proxy with a user name and password that refuses the
// CONNECT with 407, refuses it with 403, or is down. Nothing a workload
// receives (status line, headers, body), no audit record, no diagnose
// answer and no log line may contain the user name or the password.
func TestProxyCredentialsReachNoWorkloadRecordOrLog(t *testing.T) {
	validGatewayEnvironment(t)
	t.Setenv("EGRESS_PROFILES_PATH", egressProfiles(t))
	registry := filepath.Join(testutil.PrivateDir(t), "servers.json")
	if err := os.WriteFile(registry, []byte(registryJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPROOZI_ENABLED_CAPABILITIES", allModules)
	down, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	downAddress := down.Addr().String()
	_ = down.Close()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer func() {
		log.SetOutput(os.Stderr)
		slog.SetDefault(previous)
	}()
	// The Basic credentials Go sends on the CONNECT, as they would leak.
	basic := base64.StdEncoding.EncodeToString([]byte(proxyTestUser + ":" + proxyTestPassword))
	for _, tc := range []struct {
		name   string
		refuse int
	}{
		{"407 from the proxy", http.StatusProxyAuthRequired},
		{"CONNECT refused", http.StatusForbidden},
		{"proxy down", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxyURL := "http://" + url.UserPassword(proxyTestUser, proxyTestPassword).String() + "@" + downAddress
			var proxy *upstreamtest.ConnectProxy
			if tc.refuse != 0 {
				proxy = upstreamtest.NewConnectProxy(t, "127.0.0.1:1")
				proxy.Refuse = tc.refuse
				proxyURL = proxy.ProxyURL(proxyTestUser, proxyTestPassword)
			}
			clearProxyVariables(t)
			t.Setenv(upstream.HTTPSProxyEnv, proxyURL)
			cfg, err := loadStartupConfig()
			if err != nil {
				t.Fatal(err)
			}
			cfg.mcpRegistry = routetest.MCPRegistry(t)
			kubeURL, _ := url.Parse("https://kubernetes.default.svc")
			kube, _, err := newKubernetesUpstreamClient(&rest.Config{Host: kubeURL.String(), BearerToken: "token"})
			if err != nil {
				t.Fatal(err)
			}
			events := &routetest.Recorder{}
			routes, err := composeGateway(cfg, gatewayDeps{journal: diagnose.NewJournal(events, diagnose.Limits{}),
				budgets: budget.NewTracker(), upstream: newUpstreamClient(upstream.CallTimeout), model: newModelClient(),
				kubeURL: kubeURL, kube: kube, githubTokens: routetest.TokenProvider{},
				chatGPT: routetest.ChatGPTStore{}, mcp: nil})
			if err != nil {
				t.Fatal(err)
			}
			served := routetest.ServeEach(routes)
			if len(served) < 6 {
				t.Fatalf("served %d routes", len(served))
			}
			var seen bytes.Buffer
			for _, s := range served {
				header, _ := json.Marshal(s.Response.Header())
				seen.WriteString(s.Route + " " + http.StatusText(s.Response.Code) + " " + string(header) + " " +
					s.Response.Body.String() + " " + s.Diagnose + "\n")
			}
			records, _ := json.Marshal(events.Take())
			for what, text := range map[string]string{"workload answers": seen.String(), "audit records": string(records),
				"logs": logs.String(), "start-up description": cfg.proxy} {
				for _, secret := range []string{proxyTestPassword, proxyTestUser, basic} {
					if strings.Contains(text, secret) {
						t.Errorf("the %s contain the proxy's %q:\n%s", what, secret, text)
					}
				}
			}
			if proxy != nil && len(proxy.Connects()) == 0 {
				t.Fatal("no route reached the proxy")
			}
			if !strings.Contains(seen.String(), "Bad Gateway") {
				t.Fatalf("no route reported the failed upstream:\n%s", seen.String())
			}
			t.Logf("%d routes; proxy CONNECTs: %d", len(served), func() int {
				if proxy == nil {
					return 0
				}
				return len(proxy.Connects())
			}())
		})
	}
}
