package mcp

import (
	"encoding/json"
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
	ended             chan struct{}

	noticeOnce sync.Once
	noticeSent chan struct{}
}

func newToolCall() *toolCall {
	return &toolCall{ended: make(chan struct{}), noticeSent: make(chan struct{})}
}

// begin claims the call. It reports false when the request has already
// finished or made its call; otherwise the caller must call end.
func (c *toolCall) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started || c.finished {
		return false
	}
	c.started = true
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

// isCancelNotice reports whether r carries a cancellation notice. It reads a
// copy of the body, which the SDK always sends from memory.
func isCancelNotice(r *http.Request) bool {
	if r.Method != http.MethodPost || r.GetBody == nil {
		return false
	}
	body, err := r.GetBody()
	if err != nil {
		return false
	}
	defer func() { _ = body.Close() }()
	var message struct {
		Method string `json:"method"`
	}
	return json.NewDecoder(body).Decode(&message) == nil && message.Method == cancelledMethod
}
