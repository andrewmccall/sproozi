package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// The harness can serve the control socket itself, so the control client
// relays what a reply says as bounded text without control characters, on
// standard output and in its own error.
func TestControlClientRelaysOnlyPlainText(t *testing.T) {
	// A socket path must be short; the test's own directory is too long.
	dir, err := os.MkdirTemp("/tmp", "ns")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	previous := socketPath
	socketPath = filepath.Join(dir, "control.sock")
	t.Cleanup(func() { socketPath = previous })
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_, _ = io.WriteString(conn, `{"op":"quiesce","state":"stopping","waiting":"x\u001b]52;c;QUJD\u0007",`+
			`"error":"y\u009d52;c;QUJD\u009c"}`+"\n")
	}()
	var controlErr error
	out := captureStdout(t, func() { controlErr = control(harness.NativeQuiesce) })
	var reply harness.NativeReply
	if err = json.Unmarshal([]byte(out), &reply); err != nil {
		t.Fatal(err)
	}
	const plain = "y?52;c;QUJD?"
	if reply.Waiting != harness.NativeWaiting("") || reply.Error != plain {
		t.Errorf("relayed waiting %q and error %q", reply.Waiting, reply.Error)
	}
	if controlErr == nil || !strings.HasSuffix(controlErr.Error(), plain) {
		t.Errorf("client failed with %q, want %q", controlErr, plain)
	}
}
