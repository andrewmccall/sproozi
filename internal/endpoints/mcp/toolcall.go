package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// cancelNoticeTimeout bounds the wait for an upstream server to accept a
// cancellation, so an unresponsive one cannot hold an abandoned request open.
const cancelNoticeTimeout = 5 * time.Second

// toolCall tracks the one tool call a request may make, so the request closes
// its upstream session only once that call is over. The SDK tells the upstream
// server about a cancelled call in the background and sends nothing once the
// session starts closing, which would leave the tool running after the
// workload lost its authority.
type toolCall struct {
	mu                sync.Mutex
	started, finished bool
	cancelled         <-chan struct{}
	ended             chan struct{}

	noticeOnce sync.Once
	noticeSent chan struct{}
}

func newToolCall() *toolCall {
	return &toolCall{ended: make(chan struct{}), noticeSent: make(chan struct{})}
}

// begin claims the call, which ctx cancels. It reports false when the request
// has already finished or made its call; otherwise the caller must call end.
func (c *toolCall) begin(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started || c.finished {
		return false
	}
	c.started, c.cancelled = true, ctx.Done()
	return true
}

func (c *toolCall) end() { close(c.ended) }

// finish refuses any later call, waits for one that began to end, and reports
// whether one did.
func (c *toolCall) finish() bool {
	c.mu.Lock()
	c.finished = true
	started := c.started
	c.mu.Unlock()
	if started {
		<-c.ended
	}
	return started
}

// awaitCancelNotice waits until the upstream server has answered the
// cancellation notice, or cancelNoticeTimeout passes.
func (c *toolCall) awaitCancelNotice() {
	timer := time.NewTimer(cancelNoticeTimeout)
	defer timer.Stop()
	select {
	case <-c.noticeSent:
	case <-timer.C:
	}
}

func (c *toolCall) cancelNoticeSent() {
	c.noticeOnce.Do(func() { close(c.noticeSent) })
}

// callBody is the body of an accepted tools/call response. Cancelling the call
// also ends its response: the read fails, or the upstream server answers the
// closed connection with an empty body. For a JSON response the SDK treats
// either as a broken session and then sends no cancellation notice, so a
// cancelled call's response does not end until the call has, which is after
// its notice.
type callBody struct {
	io.ReadCloser
	call *toolCall
}

func (b callBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		select {
		case <-b.call.cancelled:
			<-b.call.ended
		default:
		}
	}
	return n, err
}

// messageMethod returns the JSON-RPC method r carries, or "" if it carries
// none. It reads a copy of the body, which the SDK always sends from memory.
func messageMethod(r *http.Request) string {
	if r.Method != http.MethodPost || r.GetBody == nil {
		return ""
	}
	body, err := r.GetBody()
	if err != nil {
		return ""
	}
	defer func() { _ = body.Close() }()
	var message struct {
		Method string `json:"method"`
	}
	if json.NewDecoder(body).Decode(&message) != nil {
		return ""
	}
	return message.Method
}
