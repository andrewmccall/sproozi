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
	if err = c.call("initialize", codexInitialize{Client: codexClientInfo{Name: codexClientName, Version: "1"},
		Capabilities: map[string]bool{codexExperimental: true}}, nil); err == nil {
		err = conn.WriteJSON(codexRequest{Method: codexInitialized})
	}
	if err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

type codexInitialize struct {
	Client       codexClientInfo `json:"clientInfo"`
	Capabilities map[string]bool `json:"capabilities"`
}

type codexClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// codexRequest without an ID is a notification, which has no answer.
type codexRequest struct {
	ID     int    `json:"id,omitempty"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

func (c *codexClient) close() {
	c.stop()
	_ = c.conn.Close()
}

// errCodexRefused is an error that Codex answered a call with. Its text is
// not kept.
var errCodexRefused = errors.New("codex refused")

// call sends one request and reads past notifications to its answer.
func (c *codexClient) call(method string, params, result any) error {
	c.id++
	until := time.Now().Add(15 * time.Second)
	_, _ = c.conn.SetWriteDeadline(until), c.conn.SetReadDeadline(until)
	if err := c.conn.WriteJSON(codexRequest{ID: c.id, Method: method, Params: params}); err != nil {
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
