package model_test

import (
	"encoding/json"
	"fmt"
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
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	compactionStop = "compaction"
	// onDemandUsage is the documented usage of an on-demand compaction
	// (platform.claude.com/docs/en/build-with-claude/compaction-on-demand).
	onDemandUsage = `{"input_tokens":0,"output_tokens":0,"iterations":[{"type":"compaction","input_tokens":144,"output_tokens":276}]}`
	// fallbackUsage is the documented usage of a request one model declined
	// and another answered (.../build-with-claude/refusals-and-fallback),
	// with the models' names left to the test.
	fallbackUsage = `{"input_tokens":412,"output_tokens":264,"iterations":[` +
		`{"type":"message","model":"claude-fixture","input_tokens":535,"output_tokens":0},` +
		`{"type":"fallback_message","model":"%s","input_tokens":412,"output_tokens":264}]}`
	threadRequest = `{"model":"claude-fixture","max_tokens":100,"stream":%t,"thread":%s,"messages":[{"role":"user","content":"next"}]}`
	threadCreate  = `{"type":"create"}`
	threadNext    = `{"type":"continue","previous_message_id":"msg_1"}`
)

// iterationPricing prices the fixture model at one micro-dollar a token, two
// for a cache write, and claude-other at ten.
func iterationPricing() *model.PricingTable {
	rates := anthropicFixtureRates()
	rates.CacheWrite5mMicrosPerMillionTokens = 2_000_000
	pricing := fixturePricing(rates)
	pricing.Models["claude-other"] = price.New(price.Rates{InputMicrosPerMillionTokens: 10_000_000,
		CachedInputMicrosPerMillionTokens: 10_000_000, OutputMicrosPerMillionTokens: 10_000_000})
	return pricing
}

// iterationStream is a streamed reply that reports start in message_start and
// usage, the final counts, in message_delta.
func iterationStream(start, stop, usage string) string {
	event := func(kind, fields string) string {
		return "event: " + kind + "\ndata: {\"type\":\"" + kind + "\"" + fields + "}\n\n"
	}
	return event("message_start", `,"message":{"type":"message","role":"assistant","model":"claude-fixture","stop_reason":null,"usage":`+start+`}`) +
		event("content_block_start", `,"index":0,"content_block":{"type":"compaction","content":"summary","signature":"EuYB"}`) +
		event("content_block_stop", `,"index":0`) +
		event("message_delta", `,"delta":{"stop_reason":"`+stop+`"},"usage":`+usage) +
		event("message_stop", "")
}

// serveIterations sends one call whose reply reports usage, whole or
// streamed, and checks that the reply reaches the workload unchanged.
func serveIterations(t *testing.T, streamed bool, limits api.EndpointBudget, start, stop, usage string) *streamGateway {
	t.Helper()
	reply, contentType := fmt.Sprintf(`{"type":"message","role":"assistant","model":"claude-fixture","content":[],"stop_reason":%q,"usage":%s}`,
		stop, usage), "application/json"
	if streamed {
		if start == "" {
			start = `{"input_tokens":0,"output_tokens":0}`
		}
		reply, contentType = iterationStream(start, stop, usage), eventStream
	}
	g := anthropicGatewayPriced(t, limits, respond(http.StatusOK, contentType, reply)(nil), fixedClock(), iterationPricing())
	recorder, cancel, done := g.start("/v1/messages",
		fmt.Sprintf(`{"model":"claude-fixture","max_tokens":4000,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, streamed))
	defer cancel()
	finished(t, done)
	if recorder.String() != reply {
		t.Fatalf("reply changed in relay: %q", recorder.String())
	}
	return g
}

func wholeAndStreamed(t *testing.T, name string, run func(t *testing.T, streamed bool)) {
	t.Helper()
	for _, streamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("%s/streamed %t", name, streamed), func(t *testing.T) { run(t, streamed) })
	}
}

// usage.iterations holds one entry for each pass the provider bills, and the
// top-level counts are the sum of some of them, so a call is charged the sum
// of the entries, each at the rates of the model that ran it.
func TestAnthropicIterationsAreChargedOnce(t *testing.T) {
	for _, tc := range []struct {
		name, start, stop, usage string
		units, cost              int64
	}{
		{"control, one message", "", "end_turn",
			`{"input_tokens":20,"output_tokens":2,"iterations":[{"type":"message","input_tokens":20,"output_tokens":2}]}`, 22, 22},
		{"control, no iterations", "", "end_turn", `{"input_tokens":20,"output_tokens":2,"iterations":null}`, 22, 22},
		{"control, empty iterations", "", "end_turn", `{"input_tokens":20,"output_tokens":2,"iterations":[]}`, 22, 22},
		{"compaction on demand", "", compactionStop, onDemandUsage, 420, 420},
		{"compaction on demand without a summary", "", "max_tokens", onDemandUsage, 420, 420},
		{"compaction that never ran", "", "refusal",
			`{"input_tokens":0,"output_tokens":0,"iterations":[{"type":"compaction","input_tokens":0,"output_tokens":0}]}`, 0, 0},
		{"compaction at a threshold", `{"input_tokens":23000,"output_tokens":1}`, "end_turn",
			`{"input_tokens":23000,"output_tokens":1000,"iterations":[{"type":"compaction","input_tokens":180000,"output_tokens":3500},` +
				`{"type":"message","input_tokens":23000,"output_tokens":1000}]}`, 207_500, 207_500},
		{"compaction with cache counts", "", compactionStop,
			`{"input_tokens":0,"output_tokens":0,"iterations":[{"type":"compaction","input_tokens":10,"output_tokens":20,` +
				`"cache_read_input_tokens":3000,"cache_creation_input_tokens":400,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":400,"ephemeral_1h_input_tokens":0}}]}`, 3430, 3830},
		// The documented advisor usage: the executor's two passes are the top level.
		{"advisor", "", "end_turn",
			`{"input_tokens":1760,"cache_read_input_tokens":412,"cache_creation_input_tokens":0,"output_tokens":531,"iterations":[` +
				`{"type":"message","input_tokens":412,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":89},` +
				`{"type":"advisor_message","model":"claude-other","input_tokens":823,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1612},` +
				`{"type":"message","input_tokens":1348,"cache_read_input_tokens":412,"cache_creation_input_tokens":0,"output_tokens":442}]}`,
			2703 + 2435, 2703 + 24_350},
		{"fallback", "", "end_turn", fmt.Sprintf(fallbackUsage, "claude-other"), 535 + 676, 535 + 6760},
		// The top level then counts only the second model's attempt, so it falls.
		{"fallback after some output", `{"input_tokens":535,"output_tokens":1}`, "end_turn",
			fmt.Sprintf(fallbackUsage, "claude-other"), 535 + 676, 535 + 6760},
		// Without a fallback the name is the requested model's resolved one.
		{"message with a resolved model name", "", "end_turn",
			`{"input_tokens":20,"output_tokens":2,"iterations":[{"type":"message","model":"claude-fixture-20261219","input_tokens":20,"output_tokens":2}]}`, 22, 22},
	} {
		wholeAndStreamed(t, tc.name, func(t *testing.T, streamed bool) {
			g := serveIterations(t, streamed, api.EndpointBudget{MaxUnits: 1_000_000, MaxCostMicros: 1_000_000}, tc.start, tc.stop, tc.usage)
			reason := "completed"
			if max(tc.units, tc.cost) > 4200 {
				reason = "exceeded" // above this one call's bounded reservation
			}
			g.settled(t, "provider", reason, tc.units)
			if cost := g.state(t).CostMicros; cost != tc.cost {
				t.Fatalf("cost = %d, want %d", cost, tc.cost)
			}
		})
	}
}

// Tokens of a model without a price, or of a kind of pass the gateway does
// not know, count as units; under a cost cap nothing can price them, so the
// call is charged its whole reservation (ADR 0081).
func TestAnthropicIterationsWithoutAPriceChargeTheReservation(t *testing.T) {
	for name, usage := range map[string]string{
		"fallback": fmt.Sprintf(fallbackUsage, "claude-unpriced"),
		"unknown kind": `{"input_tokens":412,"output_tokens":264,"iterations":[{"type":"message","input_tokens":412,"output_tokens":264},` +
			`{"type":"made_up","model":"claude-other","input_tokens":535,"output_tokens":0}]}`,
	} {
		wholeAndStreamed(t, name, func(t *testing.T, streamed bool) {
			g := serveIterations(t, streamed, api.EndpointBudget{MaxUnits: 1_000_000}, "", "end_turn", usage)
			g.settled(t, "provider", "completed", 1211)
			g = serveIterations(t, streamed, api.EndpointBudget{MaxUnits: 1_000_000, MaxCostMicros: 1_000_000}, "", "end_turn", usage)
			if e := g.audit.events[0]; e.UsageSource != "reservation" || e.TokensUsed <= 4000 || g.state(t).CostMicros <= 4000 ||
				!strings.Contains(g.logs.String(), `detail="administrator pricing is unavailable"`) {
				t.Fatalf("audit=%+v state=%+v log=%s", e, g.state(t), g.logs)
			}
		})
	}
}

// A breakdown the gateway cannot read, or one that cannot be the whole call,
// is charged the estimate, as any ambiguous usage is, and never settles as
// the zero or the part it reports.
func TestAnthropicIterationsThatAreAmbiguousAreEstimated(t *testing.T) {
	for name, iterations := range map[string]string{
		"missing":             `null`,
		"empty":               `[]`,
		"not a list":          `{"type":"compaction","input_tokens":144,"output_tokens":276}`,
		"null entry":          `[null]`,
		"entry without type":  `[{"input_tokens":144,"output_tokens":276}]`,
		"entry without input": `[{"type":"compaction","output_tokens":276}]`,
		"negative count":      `[{"type":"compaction","input_tokens":-1,"output_tokens":276}]`,
		"model not a string":  `[{"type":"advisor_message","model":{},"input_tokens":144,"output_tokens":276}]`,
		"overflow": `[{"type":"compaction","input_tokens":9223372036854775807,"output_tokens":0},` +
			`{"type":"compaction","input_tokens":1,"output_tokens":0}]`,
		"unknown kind of zeros": `[{"type":"made_up","input_tokens":0,"output_tokens":0}]`,
	} {
		wholeAndStreamed(t, name, func(t *testing.T, streamed bool) {
			stop, usage := compactionStop, `{"input_tokens":0,"output_tokens":0,"iterations":`+iterations+`}`
			body, contentType := `{"type":"message","role":"assistant","model":"claude-fixture","stop_reason":"`+stop+`","usage":`+usage+`}`, "application/json"
			if streamed {
				body, contentType = iterationStream(`{"input_tokens":0,"output_tokens":0}`, stop, usage), eventStream
			}
			g := anthropicGateway(t, api.EndpointBudget{MaxUnits: 1_000_000}, respond(http.StatusOK, contentType, body)(nil), fixedClock())
			_, cancel, done := g.start("/v1/messages", strings.Replace(anthropicStreamRequest, `"stream":true`, fmt.Sprintf(`"stream":%t`, streamed), 1))
			defer cancel()
			finished(t, done)
			if e := g.audit.events[0]; e.UsageSource != "estimated" || e.EndReason != "upstream_error" ||
				e.TokensUsed < inputEstimate(anthropicStreamRequest) || g.state(t).UnitsUsed != e.TokensUsed {
				t.Fatalf("audit=%+v state=%+v", e, g.state(t))
			}
		})
	}
	// Entries that add up to less than the top level are not the whole call.
	short := `{"input_tokens":5000,"output_tokens":300,"iterations":[{"type":"message","input_tokens":20,"output_tokens":2}]}`
	g := serveIterations(t, true, api.EndpointBudget{MaxUnits: 1_000_000}, "", "end_turn", short)
	if e := g.audit.events[0]; e.UsageSource != "estimated" || e.TokensUsed < 4000 {
		t.Fatalf("a partial breakdown settled the call: %+v", e)
	}
}

// A stream that has reported no input yet, as an on-demand compaction's
// message_start does, has not said the call had none. A workload that leaves
// once it has the summary is charged its request's bytes.
func TestInterruptedCompactionIsChargedItsInput(t *testing.T) {
	provider, client := newPipeProvider()
	clock := newManualClock()
	g := anthropicGateway(t, api.EndpointBudget{MaxUnits: 10_000}, client, clock.Now)
	recorder, cancel, done := g.start("/v1/messages", anthropicStreamRequest)
	stream := iterationStream(`{"input_tokens":0,"output_tokens":0}`, compactionStop, onDemandUsage)
	provider.send(t, stream[:strings.Index(stream, "event: message_delta")])
	recorder.waitFor(t, "content_block_stop")
	clock.Advance(time.Second)
	cancel()
	finished(t, done)
	g.settled(t, "estimated", "client_cancelled", inputEstimate(anthropicStreamRequest)+250)
}

// An interrupt after the counts arrived charges them, at each model's rates.
// Their output can pass max_tokens, which bounds each pass.
func TestInterruptAfterIterationsChargesThem(t *testing.T) {
	provider, client := newPipeProvider()
	g := anthropicGatewayPriced(t, api.EndpointBudget{MaxUnits: 10_000, MaxCostMicros: 100_000}, client, fixedClock(), iterationPricing())
	request := strings.Replace(anthropicStreamRequest, `"max_tokens":1000`, `"max_tokens":1000,"metadata":{"user_id":"`+strings.Repeat("u", 15_000)+`"}`, 1)
	recorder, cancel, done := g.start("/v1/messages", request)
	usage := `{"input_tokens":500,"output_tokens":900,"iterations":[{"type":"message","model":"claude-fixture","input_tokens":700,"output_tokens":800},` +
		`{"type":"fallback_message","model":"claude-other","input_tokens":500,"output_tokens":900}]}`
	stream := iterationStream(`{"input_tokens":700,"output_tokens":1}`, "end_turn", usage)
	provider.send(t, stream[:strings.Index(stream, "event: message_stop")])
	recorder.waitFor(t, "message_delta")
	cancel()
	finished(t, done)
	g.settled(t, "estimated", "client_cancelled", 2900)
	if cost := g.state(t).CostMicros; cost != 1500+14_000 {
		t.Fatalf("cost = %d, want %d", cost, 1500+14_000)
	}
}

// Copilot's Messages route uses the same handler, so it counts them too.
func TestCopilotMessagesChargeIterations(t *testing.T) {
	tracker := budget.NewTracker()
	h := model.NewCopilotHandler(model.HandlerConfig{ProviderAuth: modelauth.Workload{}, UpstreamURL: testModelUpstream,
		HTTPClient: respond(http.StatusOK, "application/json", strings.Replace(anthropicSuccess,
			`{"input_tokens":20,"output_tokens":2}`, onDemandUsage, 1))(nil), AuditLogger: audit.NewLogger(io.Discard)})
	r := httptest.NewRequest(http.MethodPost, "https://api.individual.githubcopilot.com/v1/messages", strings.NewReader(messagesBody))
	r = r.WithContext(gateway.WithIdentity(r.Context(), testExecutionGrant()))
	r.Header.Set("Authorization", "Bearer "+copilotGitHubToken)
	response := httptest.NewRecorder()
	workloadRoutes(model.CopilotIndividualAuthority, h, tracker).ServeHTTP(response, r)
	if state := observedState(t, tracker, testRunUID+"/model.inference"); response.Code != http.StatusOK || state.UnitsUsed != 420 {
		t.Fatalf("status=%d state=%+v, want 420 units", response.Code, state)
	}
}

// Continuing a message thread sends only the new messages while the provider
// bills the conversation it holds, so those calls reserve everything and run
// one at a time. Creating a thread sends the whole conversation, so those
// calls keep their bounded reservations and run together.
func TestContinuedThreadsRunOneAtATime(t *testing.T) {
	const calls, stored, limit = 8, 150_000, 5_000
	for _, tc := range []struct {
		name, thread string
		cached, most int64
	}{
		{"create", threadCreate, 0, calls},
		{"continue", threadNext, stored, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// As in TestImageBearingCallsRunOneAtATime, calls admitted in
			// parallel always overlap on the bubble's clock.
			var inFlight, most, reached atomic.Int64
			synctest.Test(t, func(t *testing.T) {
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					now := inFlight.Add(1)
					for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
					}
					time.Sleep(50 * time.Millisecond)
					inFlight.Add(-1)
					reached.Add(1)
					return modelResponse(r, strings.Replace(anthropicSuccess, `"output_tokens":2`,
						fmt.Sprintf(`"output_tokens":2,"cache_read_input_tokens":%d`, tc.cached), 1)), nil
				})}
				g := anthropicGateway(t, api.EndpointBudget{MaxUnits: limit}, client, time.Now)
				var pending []<-chan struct{}
				for range calls {
					_, cancel, done := g.start("/v1/messages", fmt.Sprintf(threadRequest, false, tc.thread))
					defer cancel()
					pending = append(pending, done)
				}
				for _, done := range pending {
					<-done
				}
			})
			if most.Load() != tc.most {
				t.Fatalf("%d calls ran at once, want %d; %d reached the provider", most.Load(), tc.most, reached.Load())
			}
		})
	}
}

// An interrupted continuation has no estimate, because its bytes do not hold
// the conversation the provider bills; an interrupted create has one.
func TestInterruptedThreadContinuationChargesTheReservation(t *testing.T) {
	for thread, want := range map[string]struct {
		source string
		units  int64
	}{
		threadNext:   {"reservation", 10_000},
		threadCreate: {"estimated", inputEstimate(fmt.Sprintf(threadRequest, true, threadCreate))},
	} {
		var name struct{ Type string }
		if err := json.Unmarshal([]byte(thread), &name); err != nil {
			t.Fatal(err)
		}
		t.Run(name.Type, func(t *testing.T) {
			provider, client := newPipeProvider()
			g := anthropicGateway(t, api.EndpointBudget{MaxUnits: 10_000}, client, fixedClock())
			recorder, cancel, done := g.start("/v1/messages", fmt.Sprintf(threadRequest, true, thread))
			<-provider.requests
			recorder.waitForHeaders(t)
			cancel()
			finished(t, done)
			g.settled(t, want.source, "client_cancelled", want.units)
		})
	}
}
