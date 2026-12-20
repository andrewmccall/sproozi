package main

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/andrewmccall/sproozi/internal/budget"
	"github.com/andrewmccall/sproozi/internal/diagnose"
	modelgateway "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/gateway/routetest"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

// The shared gateway's composed routes serve the one WebSocket that the
// provider table names, as the Docker gateway's do, and no other.
func TestComposedRoutesKeepTheRemoteControlWebSocket(t *testing.T) {
	validGatewayEnvironment(t)
	t.Setenv("EGRESS_PROFILES_PATH", egressProfiles(t))
	t.Setenv(modelAuthModeEnv, modelauth.WorkloadMode)
	t.Setenv(openAIKeyEnv, "")
	t.Setenv(copilotTokenEnv, "")
	cfg, err := loadStartupConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.mcpRegistry = routetest.MCPRegistry(t)
	kubeURL, _ := url.Parse("https://kubernetes.default.svc")
	dispatcher, err := composeGateway(cfg, gatewayDeps{journal: diagnose.NewJournal(&routetest.Recorder{}, diagnose.Limits{}),
		budgets: budget.NewTracker(), upstream: http.DefaultClient, model: http.DefaultClient, kubeURL: kubeURL, kube: http.DefaultClient,
		githubTokens: routetest.TokenProvider{}, chatGPT: routetest.ChatGPTStore{}, mcp: http.DefaultClient,
		remote: func(context.Context, *gateway.ExecutionGrant) modelgateway.RemoteAccess { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	guard := gateway.NewLeakGuard(dispatcher, nil)
	relays := 0
	for _, provider := range modelgateway.Providers() {
		if provider.RemoteRelay == "" {
			continue
		}
		relays++
		if !guard.Upgrades(provider.RemoteAuthority, provider.RemoteRelay) {
			t.Errorf("%s: the gateway refuses the WebSocket at %s%s", provider.Name, provider.RemoteAuthority, provider.RemoteRelay)
		}
		if guard.Upgrades(provider.RemoteAuthority, provider.RemoteRelay+"/other") {
			t.Errorf("%s: the gateway allows a WebSocket at another path", provider.Name)
		}
	}
	if relays == 0 {
		t.Fatal("no provider names a WebSocket, so this test proves nothing")
	}
}
