package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNativeReplyBindsOperationStateAndThread(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	const valid = `{"op":"activate","state":"active","threadId":"12345678-1234-1234-1234-123456789abc","pid":42}`
	reply, err := DecodeNativeReply([]byte(valid), "activate", "active", thread)
	if err != nil || reply.PID != 42 || reply.ThreadID != thread {
		t.Fatalf("reply=%+v error=%v", reply, err)
	}
	for _, data := range []string{
		strings.Replace(valid, `"activate"`, `"status"`, 1),
		strings.Replace(valid, `"active"`, `"prepared"`, 1),
		strings.Replace(valid, thread, "22345678-1234-1234-1234-123456789abc", 1),
		strings.Replace(valid, `"pid":42`, `"error":"failed"`, 1),
		strings.Replace(valid, `"pid":42`, `"unknown":42`, 1),
		valid + `{}`, `null`, strings.Repeat(" ", 64<<10) + valid,
	} {
		if _, err := DecodeNativeReply([]byte(data), "activate", "active", thread); err == nil {
			t.Fatalf("invalid reply accepted: %.200s", data)
		}
	}
}

func TestInitialNativeReplyBindsObservedIdentityOnce(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	const empty = `{"op":"status","state":"active"}`
	const observed = `{"op":"status","state":"active","threadId":"12345678-1234-1234-1234-123456789abc"}`
	for _, tc := range []struct {
		data, bound, want string
		ok                bool
	}{
		{empty, "", "", true}, {observed, "", thread, true}, {observed, thread, thread, true},
		{empty, thread, "", false}, {observed, "22345678-1234-1234-1234-123456789abc", "", false},
		{strings.Replace(observed, thread, "not-a-native-id", 1), "", "", false},
	} {
		reply, err := DecodeInitialNativeReply([]byte(tc.data), "status", "active", tc.bound)
		if (err == nil) != tc.ok || err == nil && reply.ThreadID != tc.want {
			t.Fatalf("bound=%q reply=%+v error=%v", tc.bound, reply, err)
		}
	}
}

func TestQuiesceNativeBindsObservedThreadBeforeCompletedTurn(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	var calls []NativeOp
	var bound string
	statusPolls := 0
	control := func(_ context.Context, op NativeOp) ([]byte, error) {
		calls = append(calls, op)
		switch op {
		case NativeGate:
			return []byte(`{"op":"gate","state":"stopping"}`), nil
		case NativeStatus:
			statusPolls++
			if statusPolls == 1 {
				return []byte(`{"op":"status","state":"stopping"}`), nil
			}
			return []byte(`{"op":"status","state":"stopping","threadId":"` + thread + `"}`), nil
		case NativeQuiesce:
			if bound == "" {
				return nil, errors.New("quiesce before binding")
			}
			return []byte(`{"op":"quiesce","state":"stopped","threadId":"` + thread + `"}`), nil
		}
		return nil, errors.New("unexpected operation")
	}
	bind := func(_ context.Context, observed string) error { bound = observed; return nil }
	got, err := QuiesceNative(t.Context(), control, "", time.Now().Add(time.Minute), bind, nil)
	if err != nil || got != thread || bound != thread {
		t.Fatalf("thread=%q bound=%q error=%v", got, bound, err)
	}
	want := []NativeOp{NativeGate, NativeStatus, NativeStatus, NativeQuiesce}
	if !slices.Equal(calls, want) {
		t.Fatalf("operations = %v, want %v", calls, want)
	}
}

func TestQuiesceNativeSeparatesLostReplyFromRejectedTurn(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	gate := []byte(`{"op":"gate","state":"stopping","threadId":"` + thread + `"}`)
	noBind := func(context.Context, string) error { return errors.New("a bound thread must not be rebound") }
	status := []byte(`{"op":"status","state":"stopping","threadId":"` + thread + `"}`)
	lost := func(_ context.Context, op NativeOp) ([]byte, error) {
		switch op {
		case NativeGate:
			return gate, nil
		case NativeStatus:
			return status, nil
		}
		return nil, errors.New("connection reset")
	}
	if _, err := QuiesceNative(t.Context(), lost, thread, time.Now().Add(time.Minute), noBind, nil); !errors.Is(err, ErrQuiesceUnacknowledged) {
		t.Fatalf("lost quiesce reply: %v", err)
	}
	rejected := func(_ context.Context, op NativeOp) ([]byte, error) {
		switch op {
		case NativeGate:
			return gate, nil
		case NativeStatus:
			return status, nil
		}
		return []byte(`{"op":"quiesce","state":"stopping","error":"no completed turn"}`), nil
	}
	_, err := QuiesceNative(t.Context(), rejected, thread, time.Now().Add(time.Minute), noBind, nil)
	if err == nil || errors.Is(err, ErrQuiesceUnacknowledged) {
		t.Fatalf("a rejected quiesce must not look like a lost reply: %v", err)
	}
}

// A first visit reported turnless stops without binding any thread, and only
// a turnless reply may end quiesce with no thread.
func TestQuiesceNativeStopsTurnlessFirstVisitWithoutBinding(t *testing.T) {
	quiesce := `{"op":"quiesce","state":"stopped","turnless":true}`
	control := func(_ context.Context, op NativeOp) ([]byte, error) {
		switch op {
		case NativeGate:
			return []byte(`{"op":"gate","state":"stopping"}`), nil
		case NativeStatus:
			return []byte(`{"op":"status","state":"stopping","turnless":true}`), nil
		case NativeQuiesce:
			return []byte(quiesce), nil
		}
		return nil, errors.New("unexpected operation")
	}
	bind := func(context.Context, string) error { return errors.New("turnless visit bound a thread") }
	got, err := QuiesceNative(t.Context(), control, "", time.Now().Add(time.Minute), bind, nil)
	if err != nil || got != "" {
		t.Fatalf("thread=%q error=%v", got, err)
	}
	quiesce = `{"op":"quiesce","state":"stopped"}`
	if _, err = QuiesceNative(t.Context(), control, "", time.Now().Add(time.Minute), bind, nil); err == nil {
		t.Fatal("quiesce without a thread or turnless report accepted")
	}
}

// A stop keeps the conversation the supervisor names once nothing runs in it,
// which a command such as /clear can have changed since the visit resumed
// another. It is bound before the quiesce, whose reply can't change it again.
func TestQuiesceNativeKeepsTheConversationTheVisitMovedTo(t *testing.T) {
	const resumed, moved = "12345678-1234-1234-1234-123456789abc", "87654321-4321-4321-4321-cba987654321"
	status, quiesced := `"threadId":"`+moved+`"`, moved
	control := func(_ context.Context, op NativeOp) ([]byte, error) {
		switch op {
		case NativeGate:
			return []byte(`{"op":"gate","state":"stopping"}`), nil
		case NativeStatus:
			return []byte(`{"op":"status","state":"stopping",` + status + `}`), nil
		case NativeQuiesce:
			return []byte(`{"op":"quiesce","state":"stopped","threadId":"` + quiesced + `"}`), nil
		}
		return nil, errors.New("unexpected operation")
	}
	bound := ""
	bind := func(_ context.Context, observed string) error { bound = observed; return nil }
	got, err := QuiesceNative(t.Context(), control, resumed, time.Now().Add(time.Minute), bind, nil)
	if err != nil || got != moved || bound != moved {
		t.Fatalf("thread=%q bound=%q error=%v", got, bound, err)
	}
	quiesced = resumed
	if _, err = QuiesceNative(t.Context(), control, resumed, time.Now().Add(time.Minute), bind, nil); err == nil {
		t.Fatal("quiesce reported another conversation than the one bound")
	}
	status = `"turnless":true`
	if _, err = QuiesceNative(t.Context(), control, resumed, time.Now().Add(time.Minute), bind, nil); err == nil {
		t.Fatal("a resumed visit was stopped without its conversation")
	}
	status = `"threadId":"../elsewhere"`
	if _, err = QuiesceNative(t.Context(), control, resumed, time.Now().Add(time.Minute), bind, nil); err == nil {
		t.Fatal("a thread that is no UUID was accepted")
	}
}

// An agent image of v0.3.2 names a resumed visit's conversation in every reply,
// at once, and only its quiesce waits for the turn. Nothing new is bound.
func TestQuiesceNativeStopsAV032Image(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	quiesced := `{"op":"quiesce","state":"stopping","waiting":"the current Codex turn to complete"}`
	control := func(_ context.Context, op NativeOp) ([]byte, error) {
		if op == NativeQuiesce {
			return []byte(quiesced), nil
		}
		return fmt.Appendf(nil, `{"op":%q,"state":"stopping","threadId":%q}`, op, thread), nil
	}
	bind := func(context.Context, string) error { return errors.New("bound again") }
	if _, err := QuiesceNative(t.Context(), control, thread, time.Now().Add(time.Minute), bind, nil); !errors.Is(err, ErrNativeTurnPending) {
		t.Fatalf("during a turn: %v", err)
	}
	quiesced = `{"op":"quiesce","state":"stopped","threadId":"` + thread + `","turnId":"turn"}`
	if got, err := QuiesceNative(t.Context(), control, thread, time.Now().Add(time.Minute), bind, nil); err != nil || got != thread {
		t.Fatalf("after it: %q, %v", got, err)
	}
}

// A quiesce reply that is still waiting becomes ErrNativeTurnPending naming
// what it waits for, not an unknown stop.
func TestQuiesceNativeReportsPendingTurn(t *testing.T) {
	const thread = "12345678-1234-1234-1234-123456789abc"
	control := func(_ context.Context, op NativeOp) ([]byte, error) {
		switch op {
		case NativeGate:
			return []byte(`{"op":"gate","state":"stopping"}`), nil
		case NativeStatus:
			return []byte(`{"op":"status","state":"stopping","threadId":"` + thread + `"}`), nil
		case NativeQuiesce:
			return []byte(`{"op":"quiesce","state":"stopping","waiting":"the current Codex turn to complete"}`), nil
		}
		return nil, errors.New("unexpected operation")
	}
	_, err := QuiesceNative(t.Context(), control, thread, time.Now().Add(time.Minute), nil, nil)
	if !errors.Is(err, ErrNativeTurnPending) || !strings.Contains(err.Error(), "current Codex turn") {
		t.Fatalf("pending quiesce: %v", err)
	}
}

// What a stop waits for comes from a socket the harness can serve, so it is
// bounded printable text in the pending stop; anything else is generic.
func TestQuiesceNativeBoundsWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	const thread = "12345678-1234-1234-1234-123456789abc"
	const plain = "the current Codex turn to complete"
	for name, test := range map[string]struct{ in, want string }{
		"plain":     {plain, plain},
		"clipboard": {"x\x1b]52;c;QUJD\x07", genericNativeWaiting},
		"C1":        {"x\u009d52;c;QUJD\u009c", genericNativeWaiting},
		"newline":   {"the turn\nto end", genericNativeWaiting},
		"too long":  {strings.Repeat("a", nativeWaitingMax+1), genericNativeWaiting},
		"at limit":  {strings.Repeat("a", nativeWaitingMax), strings.Repeat("a", nativeWaitingMax)},
	} {
		control := func(_ context.Context, op NativeOp) ([]byte, error) {
			if op != NativeQuiesce {
				return json.Marshal(NativeReply{Op: op, State: NativeStopping, ThreadID: thread})
			}
			return json.Marshal(NativeReply{Op: op, State: NativeStopping, Waiting: test.in})
		}
		_, err := QuiesceNative(t.Context(), control, thread, time.Time{}, nil, nil)
		if pending, ok := errors.AsType[*NativeTurnPending](err); !ok || pending.Waiting != test.want {
			t.Errorf("%s: pending stop %v, want it to wait for %q", name, err, test.want)
		}
	}
}

func TestNativeExitReportIsBoundedPlainText(t *testing.T) {
	raw := "\x1b[2J\x1b[1;1Hstarting\r\n\x1b]0;title\x07error: unexpected argument '--bad' found\r\n\r\nUsage: codex [OPTIONS]\r\n"
	if got := NativeExitOutput([]byte(raw), 2); got != "error: unexpected argument '--bad' found\nUsage: codex [OPTIONS]" {
		t.Fatalf("output %q", got)
	}
	// The UTF-8 C1 controls go too: a terminal reads U+009D as ESC ].
	if got := NativeExitOutput([]byte("boom \u009d52;c;QUJD\u009c\x1b]52;c;QUJD\x07 \u00a3"), 20); got != "boom 52;c;QUJD \u00a3" {
		t.Fatalf("output %q", got)
	}
	logs := "native container stopped\n" +
		NativeExitReportPrefix + `{"code":2,"cause":"exited","output":"bad flag","thread":"not-a-thread"}` + "\n" +
		NativeExitReportPrefix + `{"code":2,"cause":"exited","output":"bad flag"}` + "\n"
	report, ok := ParseNativeExitReport([]byte(logs))
	if !ok || report.Code != 2 || report.Cause != NativeExitSelf || report.Output != "bad flag" || report.Thread != "" {
		t.Fatalf("report %+v %v", report, ok)
	}
	// A report must say why the harness ended; one that does not is ignored.
	for _, cause := range []string{``, `,"cause":"quiesced"`, `,"cause":"exploded"`} {
		line := NativeExitReportPrefix + `{"code":2` + cause + `}` + "\n"
		if r, ok := ParseNativeExitReport([]byte(line)); ok {
			t.Fatalf("report without a known cause accepted: %q %+v", line, r)
		}
	}
	if _, ok = ParseNativeExitReport([]byte("nothing here\n")); ok {
		t.Fatal("report found in unrelated output")
	}
}

// A screen of box-drawing characters, as each client draws, is longer than the
// bound in bytes, and the cut falls inside a character. The report still says
// why the harness ended and which conversation was open, also from a supervisor
// that did not cut at a character.
func TestAnExitReportSurvivesAScreenOfWideCharacters(t *testing.T) {
	t.Parallel()
	const thread = "019a0000-0000-7000-8000-000000000001"
	screen := strings.Repeat("\u2500", NativeExitOutputMax)
	for end := range 3 {
		for name, output := range map[string]string{
			"cut at a character": NativeExitOutput([]byte(screen+strings.Repeat("x", end)), 20),
			"older supervisor":   (screen + strings.Repeat("x", end))[len(screen)+end-NativeExitOutputMax:],
		} {
			data, err := json.Marshal(NativeExitReport{Code: -1, Cause: NativeExitSelf, Thread: thread, Output: output})
			if err != nil {
				t.Fatal(err)
			}
			got, ok := ParseNativeExitReport(append([]byte(NativeExitReportPrefix), data...))
			if !ok || got.Thread != thread || got.Cause != NativeExitSelf || got.Output == "" || len(got.Output) > NativeExitOutputMax {
				t.Errorf("%s, %d: report %+v, %v", name, end, got, ok)
			}
		}
	}
}
