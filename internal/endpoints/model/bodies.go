package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/andrewmccall/sproozi/internal/gateway"
	"github.com/andrewmccall/sproozi/internal/modelauth"
)

const (
	// maxModelBodyBytes bounds a model request under a credential that the
	// gateway holds, and what any request takes without waiting.
	maxModelBodyBytes = 1 << 20
	// maxOwnBodyBytes bounds one under the harness's own credential. Photos
	// travel inside the request, and every later one of the conversation
	// carries them again.
	maxOwnBodyBytes = 16 << 20
	// maxHeldBytes bounds what all requests over maxModelBodyBytes hold at
	// once in one gateway process, and maxHeldByExecution what those of one
	// execution do. A request holds its body until its call ends.
	maxHeldBytes       = 256 << 20
	maxHeldByExecution = 64 << 20
	// readingBytes is what a large request counts for while it is read: its
	// encoded and its decoded body.
	readingBytes = 2 * maxOwnBodyBytes
	// maxDiscarded is how much of a refused body is read and dropped, so that
	// a harness still sending it gets the answer and not a broken connection.
	maxDiscarded = 64 << 20
	// heldWait is how long a request waits for others to end.
	heldWait = 10 * time.Second
)

var (
	errBodyTooLarge = errors.New("body exceeds the gateway limit")
	errBodiesHeld   = errors.New("the gateway holds as many large requests as it can")
)

// largeBodies is shared by every model handler of the process.
var largeBodies = newBodyPool(maxHeldBytes, maxHeldByExecution, heldWait)

// bodyPool bounds the memory that large request bodies take.
type bodyPool struct {
	total, each int64
	wait        time.Duration
	// checking admits one large body at a time to the checks of its JSON,
	// which can need many times its size for a moment.
	checking chan struct{}
	mu       sync.Mutex
	held     int64
	by       map[string]int64
	// changed is closed and replaced when bytes are given back.
	changed chan struct{}
}

func newBodyPool(total, each int64, wait time.Duration) *bodyPool {
	return &bodyPool{total: total, each: each, wait: wait, checking: make(chan struct{}, 1), by: map[string]int64{},
		changed: make(chan struct{})}
}

// take counts n bytes for execution, once they fit.
func (p *bodyPool) take(ctx context.Context, execution string, n int64) error {
	timeout := time.NewTimer(p.wait)
	defer timeout.Stop()
	for {
		p.mu.Lock()
		if p.held+n <= p.total && p.by[execution]+n <= p.each {
			p.held += n
			p.by[execution] += n
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-timeout.C:
			return errBodiesHeld
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *bodyPool) give(execution string, n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held -= n
	if p.by[execution] -= n; p.by[execution] == 0 {
		delete(p.by, execution)
	}
	close(p.changed)
	p.changed = make(chan struct{})
}

// modelBody is a decoded request body.
type modelBody struct {
	data      []byte
	pool      *bodyPool
	execution string
	// counted is what it counts for in pool; zero for a small one.
	counted int64
}

// release stops counting the body, when its call has ended.
func (b *modelBody) release() {
	if b.counted != 0 {
		b.pool.give(b.execution, b.counted)
		b.counted = 0
	}
}

// check waits for a large body's turn to be checked, and returns what ends it.
func (b *modelBody) check(ctx context.Context) (func(), error) {
	if b.counted == 0 {
		return func() {}, nil
	}
	select {
	case b.pool.checking <- struct{}{}:
		return sync.OnceFunc(func() { <-b.pool.checking }), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readModelBody reads and decodes r's body. One of at most maxModelBodyBytes,
// encoded and decoded, is not counted. A larger one is, up to limit.
func readModelBody(r *http.Request, limit int64, pool *bodyPool) (*modelBody, error) {
	encoding := r.Header.Get("Content-Encoding")
	encoded, err := io.ReadAll(io.LimitReader(r.Body, maxModelBodyBytes+1))
	if err != nil {
		return nil, err
	}
	large := len(encoded) > maxModelBodyBytes
	if !large {
		data, err := decodeBody(encoding, encoded, maxModelBodyBytes)
		if !errors.Is(err, errDecodedTooLarge) {
			return &modelBody{data: data}, err
		}
	}
	if limit <= maxModelBodyBytes || r.ContentLength > limit {
		return nil, errBodyTooLarge
	}
	body := &modelBody{pool: pool, counted: readingBytes}
	if identity, ok := gateway.IdentityFromContext(r.Context()); ok {
		body.execution = identity.Execution.UID
	}
	if err = pool.take(r.Context(), body.execution, readingBytes); err != nil {
		return nil, err
	}
	if body.data, err = readLargeBody(r, encoding, encoded, limit, large); err != nil {
		body.release()
		return nil, err
	}
	pool.give(body.execution, readingBytes-int64(cap(body.data)))
	body.counted = int64(cap(body.data))
	return body, nil
}

// readLargeBody reads what follows encoded if there is more, and decodes it.
func readLargeBody(r *http.Request, encoding string, encoded []byte, limit int64, more bool) ([]byte, error) {
	if more {
		whole := make([]byte, len(encoded), max(r.ContentLength, 2*maxModelBodyBytes))
		copy(whole, encoded)
		for {
			if int64(len(whole)) > limit {
				return nil, errBodyTooLarge
			}
			if len(whole) == cap(whole) {
				larger := make([]byte, len(whole), min(2*int64(cap(whole)), limit+1))
				copy(larger, whole)
				whole = larger
			}
			n, err := r.Body.Read(whole[len(whole):cap(whole)])
			whole = whole[:len(whole)+n]
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		encoded = whole
	}
	data, err := decodeBody(encoding, encoded, limit)
	if err == nil && int64(cap(data)) > 2*int64(len(data)) {
		data = append(make([]byte, 0, len(data)), data...)
	}
	return data, err
}

// bodyLimit is how large a request may be under auth.
func bodyLimit(auth modelauth.Authenticator) int64 {
	if auth != nil && auth.Mode() == modelauth.WorkloadMode {
		return maxOwnBodyBytes
	}
	return maxModelBodyBytes
}

// tooLargeMessage is for the person when limit is for their own sign-in: the
// harness shows it.
func tooLargeMessage(limit int64) string {
	if limit == maxModelBodyBytes {
		return "request body exceeds gateway limit"
	}
	return fmt.Sprintf("This conversation is larger than the %d MiB that Sproozi sends in one request. Photos and files count in every message "+
		"after them. Go back to before the last photo, or start a new conversation.", limit>>20)
}
