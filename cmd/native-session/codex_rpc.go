package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/gorilla/websocket"
)

// codexClientName is how the supervisor names itself to Codex's app server. It
// is the name of Codex's own daemon, which the server does not take as the
// origin of the session's model calls: that stays the terminal.
const codexClientName = "codex_app_server_daemon"

// codexMessageMax bounds one message of the app server.
const codexMessageMax = 4 << 20

// codexClient speaks to Codex's app server over its private socket, one call
// at a time. The harness runs as the supervisor's user and could answer in
// the server's place, so an answer is trusted no more than the terminal.
type codexClient struct {
	conn *websocket.Conn
	id   int
	stop func() bool
}

func dialCodex(ctx context.Context, socket string) (*codexClient, error) {
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, HandshakeTimeout: 5 * time.Second}
	conn, response, err := dialer.DialContext(ctx, "ws://localhost/", nil)
	if response != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(codexMessageMax)
	c := &codexClient{conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}
	if err = c.call("initialize", map[string]any{"clientInfo": map[string]any{"name": codexClientName, "version": "1"},
		"capabilities": map[string]any{"experimentalApi": true}}, nil); err == nil {
		err = conn.WriteJSON(map[string]any{"method": "initialized"})
	}
	if err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *codexClient) close() {
	c.stop()
	_ = c.conn.Close()
}

// errCodexRefused is an error that Codex answered a call with. Its text is
// not kept.
var errCodexRefused = errors.New("codex refused")

// call sends one request and reads past notifications to its answer.
func (c *codexClient) call(method string, params map[string]any, result any) error {
	c.id++
	until := time.Now().Add(15 * time.Second)
	_, _ = c.conn.SetWriteDeadline(until), c.conn.SetReadDeadline(until)
	request := map[string]any{"id": c.id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := c.conn.WriteJSON(request); err != nil {
		return err
	}
	for {
		var answer struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := c.conn.ReadJSON(&answer); err != nil {
			return err
		}
		if answer.Method != "" || string(answer.ID) != fmt.Sprint(c.id) {
			continue
		}
		if len(answer.Error) != 0 {
			return fmt.Errorf("%w %s", errCodexRefused, method)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(answer.Result, result)
	}
}
