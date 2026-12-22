package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/audit"
	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// A request that ended is recorded as the agent leaving only if nothing else
// ended it and the switch, read without the request's context, is still on.
func TestRefuseEndedNamesWhatEndedTheRequest(t *testing.T) {
	for name, c := range map[string]struct {
		cause   error
		access  RemoteAccess
		outcome audit.Outcome
		reason  string
	}{
		"open, no longer served": {nil, RemoteOffered, audit.RefusedPolicy, remoteOver},
		"revoked":                {proxytransport.ErrRevoked, RemoteOn, audit.RefusedPolicy, remoteOver},
		"left, switched off":     {context.Canceled, RemoteOffered, audit.RefusedPolicy, remoteOver},
		"left":                   {context.Canceled, RemoteOn, audit.Cancelled, remoteLeft},
		"request deadline":       {context.DeadlineExceeded, RemoteOn, audit.UpstreamFailed, remoteLate},
		"connection lifetime":    {proxytransport.ErrLifetime, RemoteOn, audit.UpstreamFailed, remoteLate},
		"unknown":                {http.ErrAbortHandler, RemoteOn, audit.UpstreamFailed, remoteEnded},
	} {
		t.Run(name, func(t *testing.T) {
			var recorded []audit.Event
			h := &RemoteControl{AuditLogger: eventFunc(func(e audit.Event) { recorded = append(recorded, e) }),
				Access: func(ctx context.Context, _ *gateway.ExecutionGrant) RemoteAccess {
					if ctx.Err() != nil {
						return RemoteNone
					}
					return c.access
				}}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if c.cause != nil {
				cancel(c.cause)
			}
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", strings.NewReader(""))
			h.refuseEnded(httptest.NewRecorder(), r, audit.Event{}, &gateway.ExecutionGrant{}, RemoteRoute{})
			if len(recorded) != 1 || recorded[0].Outcome != c.outcome || recorded[0].DenyReason != c.reason {
				t.Fatalf("recorded %+v", recorded)
			}
		})
	}
}

type eventFunc func(audit.Event)

func (f eventFunc) Log(e audit.Event) { f(e) }
