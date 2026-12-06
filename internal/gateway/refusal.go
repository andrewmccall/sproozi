package gateway

import (
	"context"
	"net/http"
	"sync"

	"github.com/andrewmccall/sproozi/internal/audit"
)

// RefuseText records e as refused by r through writer and writes r as a
// plain-text body, for the routes that answer git, pip, kubectl and MCP
// clients in text. The record's reason is r's message; the body adds its
// code.
func RefuseText(ctx context.Context, w http.ResponseWriter, writer audit.Writer, e audit.Event, r Refusal) {
	e.Allowed, e.DenyReason, e.Outcome = false, r.Message, r.Outcome
	Record(ctx, writer, e)
	http.Error(w, r.Text(), r.Status)
}

// ServeRefusable serves r with h, a protocol library's handler, so that code
// the library calls, such as an MCP tool, can replace the library's reply
// with a refusal through RefuseReply. The refusal is written as text in place
// of the first status, body or flush the library writes, or after h returns
// if it wrote nothing.
func ServeRefusable(w http.ResponseWriter, r *http.Request, h http.Handler) {
	replier := &refusableWriter{ResponseWriter: w}
	h.ServeHTTP(replier, r.WithContext(context.WithValue(r.Context(), refusableKey{}, replier)))
	replier.decide()
}

// RefuseReply answers the request ServeRefusable serves in ctx with refusal
// instead of the protocol library's reply. It reports false when the request
// is not served that way or its reply has begun; the library's reply then
// stands.
func RefuseReply(ctx context.Context, refusal Refusal) bool {
	replier, ok := ctx.Value(refusableKey{}).(*refusableWriter)
	if !ok {
		return false
	}
	replier.mu.Lock()
	defer replier.mu.Unlock()
	if replier.decided {
		return false
	}
	replier.refusal = &refusal
	return true
}

type refusableKey struct{}

// refusableWriter holds back the reply until it is known whether a refusal
// replaces it.
type refusableWriter struct {
	http.ResponseWriter
	mu       sync.Mutex
	refusal  *Refusal
	decided  bool
	replaced bool
}

// decide fixes, on the first write, whether the refusal replaces the reply,
// and writes the refusal if it does. It reports whether it did.
func (w *refusableWriter) decide() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.decided {
		w.decided = true
		if w.refusal != nil {
			w.replaced = true
			w.ResponseWriter.Header().Del("Cache-Control")
			http.Error(w.ResponseWriter, w.refusal.Text(), w.refusal.Status)
		}
	}
	return w.replaced
}

func (w *refusableWriter) WriteHeader(status int) {
	if !w.decide() {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *refusableWriter) Write(b []byte) (int, error) {
	if w.decide() {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *refusableWriter) Flush() {
	if w.decide() {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
