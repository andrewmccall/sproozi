package model

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/endpoints/model/price"
)

// A self-contained request with an output bound reserves its bytes plus the
// bound, priced at the highest input-side rate and the output rate.
func TestPlanReservationBoundsSelfContainedRequests(t *testing.T) {
	h := NewAnthropicHandler(HandlerConfig{Pricing: &PricingTable{Models: map[string]price.Price{"m": price.New(price.Rates{
		InputMicrosPerMillionTokens: 3_000_000, CachedInputMicrosPerMillionTokens: 300_000,
		CacheWrite5mMicrosPerMillionTokens: 3_750_000, OutputMicrosPerMillionTokens: 15_000_000})}}})
	body := []byte(`{"model":"m","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`)
	plan, err := h.planReservation(body, anthropicMessagesPath, api.EndpointBudget{MaxUnits: 100_000, MaxCostMicros: 1_000_000})
	// ceil((75 × 3.75 + 1000 × 15) micro-dollars) = 15282.
	if err != nil || !plan.bounded || !plan.sizable || plan.units != int64(len(body))+1000 || plan.costMicros != 15282 {
		t.Fatalf("plan = %+v for %d bytes", plan, len(body))
	}
	for name, unbounded := range map[string]string{
		"no output bound":           `{"model":"m","input":[]}`,
		"continued thread":          `{"model":"m","max_tokens":10,"thread":{"type":"continue","previous_message_id":"msg_1"},"messages":[]}`,
		"stored response":           `{"model":"m","max_output_tokens":10,"previous_response_id":"resp_1"}`,
		"provider web tool":         `{"model":"m","max_tokens":10,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[]}`,
		"chat web search":           `{"model":"m","max_tokens":10,"web_search_options":{},"messages":[]}`,
		"reasoning replay":          `{"model":"m","max_output_tokens":10,"input":[{"type":"reasoning","id":"rs_1","summary":[]}]}`,
		"empty encrypted reasoning": `{"model":"m","max_output_tokens":10,"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"","summary":[]}]}`,
		"remote image":              `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}}]}]}`,
		"uploaded file":             `{"model":"m","max_output_tokens":10,"input":[{"role":"user","content":[{"type":"input_file","file_id":"file-1"}]}]}`,
		"chat remote image":         `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://example.test/a.png"}}]}]}`,
		"nested tool result":        `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"document","source":{"type":"file","file_id":"f"}}]}]}]}`,
	} {
		// Each body carries the output bound of the operation it is planned for.
		path := anthropicMessagesPath
		if strings.Contains(unbounded, "max_output_tokens") {
			path = responsesPath
		}
		if plan, err := h.planReservation([]byte(unbounded), path, api.EndpointBudget{MaxUnits: 100}); err != nil || plan.bounded || plan.units != 0 {
			t.Errorf("%s: plan = %+v, want all remaining capacity", name, plan)
		}
	}
}

// A request is bounded only when all its content is text whose billed tokens
// its bytes bound, which includes replayed Anthropic thinking. Inline media,
// Responses reasoning items, Anthropic-defined client
// tools and any kind the schema doesn't know make it unbounded: it reserves
// all remaining capacity and runs alone, but its bytes still size an
// interrupt's estimate.
func TestPlanReservationBoundsOnlyTextSizedContent(t *testing.T) {
	h := NewAnthropicHandler(HandlerConfig{})
	const png = `"data:image/png;base64,iVBORw0KGgo="`
	for _, tc := range []struct {
		name, path, body string
		bounded          bool
	}{
		{"messages text", anthropicMessagesPath, `{"max_tokens":10,"system":[{"type":"text","text":"s"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"a"},{"type":"tool_use","id":"t","name":"Bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"out"}]}]}]}`, true},
		{"messages inline image", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`, false},
		{"messages inline document", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}]}]}`, false},
		{"messages image in a tool result", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}]}`, false},
		{"messages thinking", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"EqQB"}]}]}`, true},
		{"messages redacted thinking", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"EqQB"}]}]}`, true},
		{"messages bash tool", anthropicMessagesPath, `{"max_tokens":10,"tools":[{"type":"bash_20250124","name":"bash"}],"messages":[]}`, false},
		{"messages text editor tool", anthropicMessagesPath, `{"max_tokens":10,"tools":[{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}],"messages":[]}`, false},
		{"messages computer tool", anthropicMessagesPath, `{"max_tokens":10,"tools":[{"type":"computer_toolset_20260801"}],"messages":[]}`, false},
		{"messages made-up block", anthropicMessagesPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"made_up","text":"hi"}]}]}`, false},
		{"messages made-up system block", anthropicMessagesPath, `{"max_tokens":10,"system":[{"type":"made_up"}],"messages":[]}`, false},
		{"responses text", responsesPath, `{"max_output_tokens":10,"instructions":"i","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]},{"type":"function_call","call_id":"c","name":"bash","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"out"}],"tools":[{"type":"function","name":"bash"}]}`, true},
		{"responses data-URL image", responsesPath, `{"max_output_tokens":10,"input":[{"role":"user","content":[{"type":"input_image","image_url":` + png + `}]}]}`, false},
		{"responses inline file", responsesPath, `{"max_output_tokens":10,"input":[{"role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,AAAA"}]}]}`, false},
		{"responses image in a tool output", responsesPath, `{"max_output_tokens":10,"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":` + png + `}]}]}`, false},
		{"responses encrypted reasoning", responsesPath, `{"max_output_tokens":10,"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","summary":[]}]}`, false},
		{"responses made-up item", responsesPath, `{"max_output_tokens":10,"input":[{"type":"made_up"}]}`, false},
		{"responses made-up part", responsesPath, `{"max_output_tokens":10,"input":[{"role":"user","content":[{"type":"made_up","text":"hi"}]}]}`, false},
		{"responses made-up tool", responsesPath, `{"max_output_tokens":10,"input":"hi","tools":[{"type":"made_up"}]}`, false},
		{"chat text", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"system","content":"s"},{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"bash","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"out"}],"tools":[{"type":"function","function":{"name":"bash"}}]}`, true},
		{"chat data-URL image", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":` + png + `}}]}]}`, false},
		{"chat input audio", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`, false},
		{"chat inline file", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,AAAA"}}]}]}`, false},
		{"chat audio reference", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"assistant","audio":{"id":"audio_1"}}]}`, false},
		{"chat made-up part", chatCompletionsPath, `{"max_tokens":10,"messages":[{"role":"user","content":[{"type":"made_up","text":"hi"}]}]}`, false},
	} {
		plan, err := h.planReservation([]byte(tc.body), tc.path, api.EndpointBudget{MaxUnits: 100_000})
		if err != nil || plan.bounded != tc.bounded || !plan.sizable {
			t.Errorf("%s: plan = %+v, %v; want bounded=%v and sizable", tc.name, plan, err, tc.bounded)
		}
	}
}

// Replayed Anthropic thinking carries the reasoning the provider bills for
// inline, encrypted in a thinking block's signature or a redacted block's
// data, so it is bounded and the whole serialized block counts: a longer
// signature or data reserves that many more units (ADR 0091).
func TestReplayedThinkingReservesItsWholeBlock(t *testing.T) {
	h := NewAnthropicHandler(HandlerConfig{})
	for _, block := range []string{
		`{"type":"thinking","thinking":"%s","signature":"%s"}`,
		`{"type":"redacted_thinking","data":"%s%s"}`,
	} {
		for _, opaque := range []int{4, 4_000} {
			body := `{"max_tokens":10,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` +
				fmt.Sprintf(block, "step", strings.Repeat("E", opaque)) +
				`,{"type":"tool_use","id":"t","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"out"}]}]}`
			plan, err := h.planReservation([]byte(body), anthropicMessagesPath, api.EndpointBudget{MaxUnits: 100_000})
			if err != nil || !plan.bounded || plan.units != int64(len(body))+10 {
				t.Errorf("%s with %d opaque bytes: plan = %+v, %v; want bounded with units %d", block, opaque, plan, err, len(body)+10)
			}
		}
	}
}

// Every content kind and tool type the schema lists is bounded, a made-up one
// on each operation is not, and a bounded request that carries tools
// reserves the provider's tool prompt on top of its bytes.
func TestOperationSchemasBoundTheirListedKindsOnly(t *testing.T) {
	h := NewAnthropicHandler(HandlerConfig{})
	plan := func(path string, op operation, content, tools string) reservationPlan {
		body := `{"` + op.outputBounds[0] + `":10,"` + op.content[len(op.content)-1] +
			`":[{"role":"user","content":[` + content + `]}]` + tools + `}`
		p, err := h.planReservation([]byte(body), path, api.EndpointBudget{MaxUnits: 100_000})
		if err != nil {
			t.Fatal(err)
		}
		if p.bounded {
			want := int64(len(body)) + 10
			if tools != "" {
				want += op.toolPrompt
			}
			if p.units != want {
				t.Errorf("%s %s%s: units = %d, want %d", path, content, tools, p.units, want)
			}
		}
		return p
	}
	for path, op := range operations {
		for kind := range op.kinds {
			if p := plan(path, op, `{"type":"`+kind+`"}`, ""); !p.bounded {
				t.Errorf("%s: listed kind %q is not bounded: %+v", path, kind, p)
			}
		}
		for _, tool := range op.tools {
			entry := `{"name":"t"}`
			if tool != "" {
				entry = `{"type":"` + tool + `","name":"t"}`
			}
			if p := plan(path, op, `"text"`, `,"tools":[`+entry+`]`); !p.bounded {
				t.Errorf("%s: listed tool type %q is not bounded: %+v", path, tool, p)
			}
		}
		if p := plan(path, op, `{"type":"made_up"}`, ""); p.bounded || !p.sizable {
			t.Errorf("%s: a made-up content kind is bounded or unsizable: %+v", path, p)
		}
		if p := plan(path, op, `"text"`, `,"tools":[{"type":"made_up","name":"t"}]`); p.bounded || !p.sizable {
			t.Errorf("%s: a made-up tool type is bounded or unsizable: %+v", path, p)
		}
	}
}

// Every harness request shape recorded in the repository's verifiers keeps
// its reservation class: the text and tool shapes Claude Code and Copilot send
// stay bounded, so their parallel calls are not made to run one at a time.
func TestRecordedHarnessRequestShapesKeepTheirReservations(t *testing.T) {
	data, err := os.ReadFile("testdata/harness-request-shapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var shapes []struct {
		Name, Path string
		Bounded    bool
		Body       json.RawMessage
	}
	if err := json.Unmarshal(data, &shapes); err != nil {
		t.Fatal(err)
	}
	h := NewAnthropicHandler(HandlerConfig{})
	for _, shape := range shapes {
		plan, err := h.planReservation(shape.Body, shape.Path, api.EndpointBudget{MaxUnits: 1_000_000})
		if err != nil || plan.bounded != shape.Bounded || !plan.sizable {
			t.Errorf("%s: plan = %+v, %v; want bounded=%v and sizable", shape.Name, plan, err, shape.Bounded)
		}
	}
}

// Only message content is a reference; tool inputs and inline data are not.
func TestUnsizableReferenceInspectsOnlyContent(t *testing.T) {
	for body, want := range map[string]bool{
		`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"WebFetch","input":{"url":"https://example.test"}}]}]}`: false,
		`{"input":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}`:                                                  false,
		`{"input":[{"type":"input_image","image_url":"https://example.test/a.png"}]}`:                                                  true,
		`{"conversation":"conv_1","input":[]}`:                                                                                         true,
		`{"prompt":"legacy completion text"}`:                                                                                          false,
		`{"prompt":{"id":"pmpt_1"}}`:                                                                                                   true,
		`{"thread":{"type":"continue","previous_message_id":"msg_1"},"messages":[]}`:                                                   true,
		`{"thread":{"type":"create"},"messages":[]}`:                                                                                   false,
		`{"thread":null,"messages":[]}`:                                                                                                false,
		`{"thread":{"type":"create","previous_message_id":"msg_1"},"messages":[]}`:                                                     true,
		`{"thread":{"type":"made_up"},"messages":[]}`:                                                                                  true,
		`{"thread":"msg_1","messages":[]}`:                                                                                             true,
		`{"input":[{"type":"item_reference","id":"msg_1"}]}`:                                                                           true,
		`{"input":[{"id":"msg_1"}]}`:                                                                                                   true,
		`{"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","summary":[]}]}`:                                       false,
		`{"input":[{"type":"message","id":"msg_1","role":"user","content":"hi"}]}`:                                                     false,
	} {
		if got := unsizableReference([]byte(body)); got != want {
			t.Errorf("%s: unsizable = %v, want %v", body, got, want)
		}
	}
}

func TestEventScannerSplitsWholeEventsAcrossChunks(t *testing.T) {
	var scanner eventScanner
	var events []string
	for _, chunk := range []string{"data: a\n", "\ndata: b\r\n", "\r\nda", "ta: c\n\n", "data: partial"} {
		scanner.add([]byte(chunk))
		for event := scanner.next(); event != nil; event = scanner.next() {
			events = append(events, string(event))
		}
	}
	if len(events) != 3 || events[0] != "data: a\n\n" || events[1] != "data: b\r\n\r\n" || events[2] != "data: c\n\n" ||
		string(scanner.rest()) != "data: partial" {
		t.Fatalf("events = %q", events)
	}
}

// If its gateway stops, a call is charged its request bytes ÷ 4 and its whole
// maximum duration at R, capped at its output bound; an unsizable request is
// charged its whole reservation. The lease expires after the call's deadline.
func TestRecoveryChargesTheWholeCallDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	call := &modelCall{h: &Handler{}, ctx: ctx, plan: reservationPlan{sizable: true}, body: make([]byte, 400),
		limits: api.EndpointBudget{MaxUnits: 1_000_000}}
	recovery := call.recovery()
	if recovery.Units < 100+299_000 || recovery.Units > 100+300_000 || !recovery.ExpiresAt.Equal(deadline.Add(recoveryMargin)) {
		t.Fatalf("recovery = %+v", recovery)
	}
	call.plan.outputBound = 1000
	if recovery := call.recovery(); recovery.Units != 1100 {
		t.Fatalf("bounded recovery = %+v", recovery)
	}
	// Under a cost cap with no rates to price the estimate, the cost charged
	// is the whole reservation, never 0.
	call.limits.MaxCostMicros = 1_000_000
	if recovery := call.recovery(); recovery.Units != 1100 || recovery.CostMicros != math.MaxInt64 {
		t.Fatalf("unpriced recovery = %+v", recovery)
	}
	call.plan.sizable = false
	if recovery := call.recovery(); recovery.Units != math.MaxInt64 {
		t.Fatalf("unsizable recovery = %+v", recovery)
	}
}
