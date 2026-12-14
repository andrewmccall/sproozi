package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// TestPortForwarderFallsBackToSPDYWhenWebSocketIsRefused drives the
// port-forward dialer against an API server that refuses every upgrade. The
// dialer must try the WebSocket protocol and then SPDY, as it does against
// an API server without WebSocket port-forwarding.
func TestPortForwarderFallsBackToSPDYWhenWebSocketIsRefused(t *testing.T) {
	var mu sync.Mutex
	var upgrades []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upgrades = append(upgrades, strings.ToLower(r.Header.Get("Upgrade")))
		mu.Unlock()
		http.Error(w, "upgrade refused", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	config := &rest.Config{Host: server.URL}
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := portForwarder(config, kube, "sandbox")(ctx, "executor", 8443)
	if err == nil {
		_ = conn.Close()
		t.Fatal("port-forward succeeded against a server that refuses upgrades")
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(upgrades, []string{"websocket", "spdy/3.1"}) {
		t.Fatalf("upgrades tried = %q, want WebSocket then SPDY; error: %v", upgrades, err)
	}
}
