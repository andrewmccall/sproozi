package upstreamtest

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fatalRecorder is a testing.TB whose Fatalf records the message and stops
// the function under test, so a test can check that it fails.
type fatalRecorder struct {
	testing.TB
	message string
}

type stopped struct{}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.message = fmt.Sprintf(format, args...)
	panic(stopped{})
}

func (r *fatalRecorder) Fatal(args ...any) { r.Fatalf("%s", fmt.Sprint(args...)) }

// fails runs f with a fatalRecorder and returns its failure message, or ""
// when f did not fail.
func fails(t *testing.T, f func(testing.TB)) (message string) {
	r := &fatalRecorder{TB: t}
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(stopped); !ok {
				panic(v)
			}
			message = r.message
		}
	}()
	f(r)
	return ""
}

func TestDialerReadsOnlyANetDialer(t *testing.T) {
	var got string
	if message := fails(t, func(tb testing.TB) {
		got = dialer(tb, (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: -1}).DialContext)
	}); message != "" || got != "net.Dialer(timeout:5s,keep-alive:-1ns)" {
		t.Fatalf("a net.Dialer reads %q (failure %q)", got, message)
	}
	// A tls.Dialer method value has another code pointer: it is named, never
	// read as a net.Dialer.
	if message := fails(t, func(tb testing.TB) {
		got = dialer(tb, (&tls.Dialer{NetDialer: &net.Dialer{}}).DialContext)
	}); message != "" || !strings.Contains(got, "tls.(*Dialer).DialContext") {
		t.Fatalf("a tls.Dialer reads %q (failure %q)", got, message)
	}
	if message := fails(t, func(tb testing.TB) {
		dialer(tb, (&net.Dialer{Timeout: 11 * time.Hour}).DialContext)
	}); !strings.Contains(message, "implausible") {
		t.Fatalf("an implausible dial timeout gave failure %q", message)
	}
}

func TestRoundTripperFieldFailsOnAnythingButATransport(t *testing.T) {
	type holder struct {
		transport http.RoundTripper
		count     int
	}
	for name, read := range map[string]func(testing.TB){
		"missing field":    func(tb testing.TB) { RoundTripperField(tb, &holder{}, "other") },
		"not a transport":  func(tb testing.TB) { RoundTripperField(tb, &holder{}, "count") },
		"no transport":     func(tb testing.TB) { RoundTripperField(tb, &holder{}, "transport") },
		"not a struct ptr": func(tb testing.TB) { RoundTripperField(tb, holder{}, "transport") },
	} {
		if fails(t, read) == "" {
			t.Errorf("%s: RoundTripperField did not fail", name)
		}
	}
	h := &holder{transport: http.DefaultTransport, count: 1}
	if fails(t, func(tb testing.TB) {
		if RoundTripperField(tb, h, "transport") != http.DefaultTransport {
			tb.Fatal("wrong transport")
		}
	}) != "" {
		t.Fatal("RoundTripperField failed on a transport")
	}
}
