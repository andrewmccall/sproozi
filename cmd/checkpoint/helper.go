package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/reaper"
)

const helperReceiptName = "restore.json"

// The helper's private directory, its control socket and the published
// pair. Tests point them at temporary directories.
var (
	helperDirectory = "/tmp/sproozi-checkpoint"
	helperSocket    = "/tmp/sproozi-checkpoint/control.sock"
	helperTarget    = "/workspace/session"
)

// Receipt stages. A restore writes restoring before it publishes the target
// and restored once the published pair is durable, so every interruption
// leaves a receipt that names how far it got.
const (
	stageRestoring = "restoring"
	stageRestored  = "restored"
)

// restoreReceipt is the helper's private record of the one artifact it
// restores. It cannot be supplied by the native worker or the checkpoint.
type restoreReceipt struct {
	Stage    string                     `json:"stage"`
	Metadata checkpoint.Acknowledgement `json:"metadata"`
}

// readReceipt reads the receipt; ok is false when there is none.
func readReceipt() (restoreReceipt, bool, error) {
	var r restoreReceipt
	data, err := privatefs.ReadFile(filepath.Join(helperDirectory, helperReceiptName), 64<<10)
	if os.IsNotExist(err) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&r) != nil || decoder.More() || (r.Stage != stageRestoring && r.Stage != stageRestored) {
		return r, false, errors.New("checkpoint helper restore receipt is unreadable")
	}
	return r, true, nil
}

// writeReceipt replaces the receipt atomically: a crash leaves the previous
// receipt or the new one, never part of either.
func writeReceipt(r restoreReceipt) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return privatefs.Replace(helperDirectory, helperReceiptName, data)
}

// notes are what the next capture goes by: a line for each file that could not be read
// to its end and for each part that failed, and one for the part that runs now. Only a
// capture that was killed leaves that last one behind, so its part failed too.
type notes struct {
	mu      sync.Mutex
	skipped []string
	failed  []checkpoint.Failure
	running checkpoint.Part
}

const (
	notesName = "notes"
	lockName  = "capture.lock"
	// The kinds of line. A name is quoted, as it can be any bytes.
	noteUnread = "unread"
	noteFailed = "failed"
	noteSlow   = "slow"
	noteRuns   = "runs"
	// maxNotes is more than as many captures as one stop makes can write.
	maxNotes = 4 << 20
)

// read reads what earlier captures noted. ours: this one killed the last, which says
// nothing about its part.
func (n *notes) read(ours bool) error {
	data, err := privatefs.ReadFile(filepath.Join(helperDirectory, notesName), maxNotes)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		kind, text, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		switch kind {
		case noteUnread:
			name, err := strconv.Unquote(text)
			if err != nil {
				return errors.New("checkpoint helper notes are unreadable")
			}
			n.skipped = append(n.skipped, name)
		case noteFailed, noteSlow:
			n.failed = append(n.failed, checkpoint.Failure{Part: checkpoint.Part(text), Slow: kind == noteSlow})
		case noteRuns:
			if !ours {
				n.failed = append(n.failed, checkpoint.Failure{Part: checkpoint.Part(text)})
			}
		}
	}
	return nil
}

// write replaces the notes. Without them the next capture only does what this one did.
func (n *notes) write() {
	var text strings.Builder
	for _, name := range n.skipped {
		text.WriteString(noteUnread + " " + strconv.Quote(name) + "\n")
	}
	for _, f := range n.failed {
		kind := noteFailed
		if f.Slow {
			kind = noteSlow
		}
		text.WriteString(kind + " " + string(f.Part) + "\n")
	}
	if n.running != "" {
		text.WriteString(noteRuns + " " + string(n.running) + "\n")
	}
	_ = privatefs.Replace(helperDirectory, notesName, []byte(text.String()))
}

func (n *notes) begin(p checkpoint.Part) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.running = p
	n.write()
}

// end notes that nothing runs and nothing failed.
func (n *notes) end() { n.begin("") }

// skip notes a file for the next capture to leave out.
func (n *notes) skip(name string) {
	n.mu.Lock()
	n.skipped = append(n.skipped, name)
	n.mu.Unlock()
	n.end()
}

// fail notes that the part that runs failed. It counts twice when its time ran out and
// there is none for a try that is as long.
func (n *notes) fail(slow, hurried bool) {
	n.mu.Lock()
	if n.running != "" {
		n.failed = append(n.failed, checkpoint.Failure{Part: n.running, Slow: slow})
		if slow && hurried {
			n.failed = append(n.failed, checkpoint.Failure{Part: n.running, Slow: slow})
		}
	}
	n.mu.Unlock()
	n.end()
}

// takeOver ends a capture that still runs, whose placement no longer waits for it, and
// keeps any other from running beside this one. killed: it did not end when it was asked to.
func takeOver(ctx context.Context) (_ *os.File, killed bool, _ error) {
	name := filepath.Join(helperDirectory, lockName)
	for try := 0; ; try++ {
		lock, err := privatefs.Lock(name)
		if err == nil {
			if err = lock.Truncate(0); err == nil {
				_, err = lock.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
			}
			if err != nil {
				return nil, killed, errors.Join(err, privatefs.UnlockClose(lock))
			}
			return lock, killed, nil
		}
		if !errors.Is(err, privatefs.ErrLocked) {
			return nil, killed, err
		}
		if data, readErr := os.ReadFile(name); readErr == nil && try%takeOverTries == 0 {
			if pid, pidErr := strconv.Atoi(string(data)); pidErr == nil && pid > 1 && pid != os.Getpid() {
				if running, findErr := os.FindProcess(pid); findErr == nil {
					if try == 0 {
						_ = running.Signal(syscall.SIGTERM)
					} else {
						_ = running.Kill()
						killed = true
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, killed, ctx.Err()
		case <-time.After(takeOverEvery):
		}
	}
}

// A capture that was asked to end has takeOverTries times takeOverEvery to do so. Tests
// shorten it.
var takeOverTries = 50

const takeOverEvery = 100 * time.Millisecond

// requireRestored refuses capture before an acknowledged restore.
func requireRestored() error {
	r, ok, err := readReceipt()
	if err != nil {
		return err
	}
	if !ok || r.Stage != stageRestored {
		return errors.New("checkpoint helper has no acknowledged restore to capture")
	}
	return nil
}

// finishAllowed refuses to end the helper while a restore it started is
// unacknowledged; repeating prepare completes it. A helper that never
// restored may finish.
func finishAllowed() error {
	r, ok, err := readReceipt()
	if err != nil {
		return err
	}
	if ok && r.Stage == stageRestoring {
		return errors.New("checkpoint helper restore is unfinished; repeat prepare before finish")
	}
	return nil
}

// The finish request and its reply on the helper's control socket. The
// request is read by its length, not to the end of the stream, so the
// client keeps its connection open until it has read the reply.
const (
	finishRequest = "finish\n"
	finishReply   = "finished\n"
)

// finishReplyGrace bounds how long the helper, once it has acknowledged a
// finish, waits for its client to close before it exits. Tests shorten it.
var finishReplyGrace = 10 * time.Second

// hold keeps the quota-backed volume mounted after the native container stops.
// Its private socket and receipt are never mounted into the native container.
func hold(until deadline.Deadline) error {
	if until.Passed(time.Now()) {
		return errors.New("checkpoint helper deadline expired")
	}
	// As the container's PID 1, reap what the commands run in the container
	// leave behind, such as a detached Git; hold starts no process of its
	// own (ADR 0094).
	reaper.ReapOrphans()
	if err := os.Mkdir(helperDirectory, 0700); err != nil {
		return err
	}
	if err := os.Chmod(helperDirectory, 0700); err != nil {
		return err
	}
	listener, err := net.Listen("unix", helperSocket)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if err = os.Chmod(helperSocket, 0600); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	return serve(ctx, until, listener)
}

// serve answers connections on listener until one asks it to finish, which
// it acknowledges, or until ctx ends or until passes, whose last minutes count
// only while the host is awake (deadline.Held). It closes listener.
func serve(ctx context.Context, until deadline.Deadline, listener net.Listener) error {
	ctx, expire := context.WithCancelCause(ctx)
	defer expire(nil)
	go func() {
		select {
		case <-ctx.Done():
		case <-until.Held(ctx.Done()):
			expire(context.DeadlineExceeded)
		}
		_ = listener.Close()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return err
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		request := make([]byte, len(finishRequest))
		if _, err = io.ReadFull(conn, request); err == nil && string(request) == finishRequest {
			_, _ = conn.Write([]byte(finishReply))
			// Returning ends the helper, its container's main process, and so
			// the container, which can kill the finish command before the
			// placement receives its exit status. The command closes only
			// once it has read the reply to its end, which the half-close
			// marks, so wait for that, within a bound.
			if half, ok := conn.(interface{ CloseWrite() error }); ok {
				_ = half.CloseWrite()
			}
			_ = conn.SetReadDeadline(time.Now().Add(finishReplyGrace))
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			return nil
		}
		_ = conn.Close()
	}
}

func finish() error {
	if err := finishAllowed(); err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", helperSocket, time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	// The connection stays open for writing: the helper waits for it to
	// close, once this command has read the reply.
	if _, err = conn.Write([]byte(finishRequest)); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(conn, 16))
	if err != nil || string(data) != finishReply {
		return fmt.Errorf("checkpoint helper finish was not acknowledged")
	}
	return nil
}

// prepare restores the saved session with that digest and retains an exact
// acknowledgement in the helper's private filesystem. It cannot be supplied by the
// native worker or the checkpoint.
func prepare(ctx context.Context, from *checkpoint.Reader, kind harness.NativeKind, digest string,
	output io.Writer) error {
	ack := checkpoint.Acknowledgement{Harness: kind, ThreadID: from.Summary.ThreadID, SHA256: digest}
	return restoreOnce(ack, output, func() error { return from.Restore(ctx, kind, helperTarget, digest) })
}

// restoreOnce publishes the pair for meta through publish at most once per
// helper, and writes meta to output once the pair is acknowledged. An
// identical retry of an acknowledged restore returns the same metadata; a
// different artifact conflicts. A retry of an unacknowledged one redoes it:
// the agent stays inert until prepare succeeds, so whatever is at the target
// is that restore's own unfinished work. A target with no receipt was not
// published by this helper and is refused.
func restoreOnce(meta checkpoint.Acknowledgement, output io.Writer, publish func() error) error {
	r, ok, err := readReceipt()
	if err != nil {
		return err
	}
	if ok && r.Metadata != meta {
		return errors.New("checkpoint helper restore intent conflicts")
	}
	switch {
	case ok && r.Stage == stageRestored:
		if err = validateRestoredPair(meta.Harness); err != nil {
			return err
		}
		return writeMetadata(meta, output)
	case ok:
		if err = os.RemoveAll(helperTarget); err != nil {
			return err
		}
	default:
		if _, err = os.Lstat(helperTarget); !os.IsNotExist(err) {
			return errors.New("checkpoint helper target exists without a restore receipt")
		}
		if err = writeReceipt(restoreReceipt{Stage: stageRestoring, Metadata: meta}); err != nil {
			return err
		}
	}
	if err = publish(); err != nil {
		return err
	}
	if err = syncDirectory(filepath.Dir(helperTarget)); err != nil {
		return err
	}
	if err = writeReceipt(restoreReceipt{Stage: stageRestored, Metadata: meta}); err != nil {
		return err
	}
	return writeMetadata(meta, output)
}

// writeMetadata writes the restore acknowledgement the placement reads.
func writeMetadata(meta checkpoint.Acknowledgement, output io.Writer) error {
	document, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	_, err = output.Write(document)
	return err
}

func syncDirectory(path string) error {
	parent, err := os.Open(path)
	if err != nil {
		return err
	}
	err = parent.Sync()
	closeErr := parent.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return nil
}

func validateRestoredPair(kind harness.NativeKind) error {
	directory, err := harness.NativeDirectory(kind)
	if err != nil {
		return err
	}
	paths := []string{helperTarget, filepath.Join(helperTarget, directory), filepath.Join(helperTarget, "workspace")}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			return errors.New("checkpoint helper restored pair is missing or unsafe")
		}
	}
	return nil
}
