package model_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/budget"
	model "github.com/andrewmccall/sproozi/internal/endpoints/model"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

// An image's billed tokens are not bounded by its bytes: Anthropic bills a
// 1092×1092 image about 1,590 tokens however small its encoding, here a
// 248-byte 1-bit PNG (platform.claude.com/docs/en/build-with-claude/vision).
// Requests that carry images are therefore unbounded: they run one at a time,
// so a run's provider consumption passes its cap by at most the one call
// that found the remainder too small, not by every call admitted in
// parallel. Before, five such calls were admitted together and the provider
// billed 3.8 times the cap.
func TestImageBearingCallsRunOneAtATime(t *testing.T) {
	img := image.NewPaletted(image.Rect(0, 0, 1092, 1092), color.Palette{color.Black, color.White})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(encoded.Bytes())
	const images = 20
	const tokensPerImage = 1092 * 1092 / 750
	blocks := make([]string, images)
	for i := range blocks {
		blocks[i] = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}`
	}
	body := `{"model":"claude-fixture","max_tokens":10,"messages":[{"role":"user","content":[` +
		strings.Join(blocks, ",") + `]}]}`
	const inputTokens = images * tokensPerImage
	const calls = 5
	limit := int64(calls * (len(body) + 10)) // what five bounded reservations would have held

	// The provider is served in memory inside a synctest bubble, so each call
	// it holds keeps the bubble's clock still until every other call is
	// running or waiting: calls admitted in parallel always overlap.
	var inFlight, most, consumed atomic.Int64
	var tracker *budget.Tracker
	synctest.Test(t, func(t *testing.T) {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			now := inFlight.Add(1)
			for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
			}
			time.Sleep(50 * time.Millisecond) // on the bubble's clock
			consumed.Add(inputTokens + 10)
			inFlight.Add(-1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"type":"message","role":"assistant","model":"claude-fixture","content":[],`+
				`"stop_reason":"end_turn","usage":{"input_tokens":%d,"output_tokens":10}}`, inputTokens)
		})
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			upstream.ServeHTTP(w, r)
			return w.Result(), nil
		})}
		identity := testExecutionGrant()
		identity.Policy.Spec.Budgets[api.CapabilityModelInference] = api.EndpointBudget{MaxUnits: limit}
		tracker = budget.NewTracker()
		h := model.NewAnthropicHandler(model.HandlerConfig{ProviderAuth: modelauth.AnthropicAPIKey{Key: testAnthropicSecret},
			UpstreamURL: "https://upstream.test", HTTPClient: client, AuditLogger: audit.NewLogger(io.Discard)})
		routes := gateway.Dispatcher{model.AnthropicAuthority: {Capability: api.CapabilityModelInference, Handler: h, Budgets: tracker}}
		codes := make(chan int, calls)
		for range calls {
			go func() {
				req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(body))
				req = req.WithContext(gateway.WithIdentity(req.Context(), identity))
				w := httptest.NewRecorder()
				routes.ServeHTTP(w, req)
				codes <- w.Code
			}()
		}
		for range calls {
			<-codes
		}
	})
	state := observedState(t, tracker, testRunUID+"/model.inference")
	t.Logf("cap=%d units, provider consumed=%d, most in flight=%d, ledger usedUnits=%d",
		limit, consumed.Load(), most.Load(), state.UnitsUsed)
	if most.Load() != 1 {
		t.Fatalf("%d image-bearing calls ran at once, want one", most.Load())
	}
	if consumed.Load() > limit+inputTokens+10 {
		t.Fatalf("provider consumed %d, more than the cap %d plus one call", consumed.Load(), limit)
	}
}
