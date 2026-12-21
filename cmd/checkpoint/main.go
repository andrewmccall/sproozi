// Command checkpoint is a fixed-purpose trusted placement helper. It transfers
// continuity bytes only; the placement service owns process fencing, admission,
// transport authentication, quota-backed staging and activation.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

type selections []string

func (s *selections) String() string { return fmt.Sprint([]string(*s)) }
func (s *selections) Set(value string) error {
	*s = append(*s, value)
	return nil
}

// memoryLimit is what a command's own heap may grow to before it is collected
// harder. A Docker placement gives the helper the volume and 256 MiB, as a
// restore's files count as its memory, and Git needs some too. It is soft, so a
// command that needs more still gets it.
const memoryLimit = 256 << 20

func main() {
	debug.SetMemoryLimit(memoryLimit)
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, checkpoint.HelperFailurePrefix, err)
		os.Exit(exitCode(os.Args[1:], err))
	}
}

// exitCode is the code the helper ends with after err. A capture says why it failed
// (checkpoint.ExitStateRefused and the codes beside it), because that decides what a
// stop keeps, and a restore has a code of its own. Every other command fails with 1,
// as an older helper does for a command that it doesn't know.
func exitCode(args []string, err error) int {
	switch {
	case err == nil:
		return 0
	case len(args) > 0 && args[0] == checkpoint.CaptureCommand:
		return checkpoint.CaptureExitCode(err)
	case len(args) > 0 && args[0] == checkpoint.PrepareCommand:
		return checkpoint.ExitPrepareFailed
	case len(args) > 0 && args[0] == checkpoint.AdoptCommand && errors.Is(err, errNothingToTakeOver):
		return checkpoint.ExitNothingToTakeOver
	}
	return 1
}

func run(args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("capture or restore is required")
	}
	if len(args) == 1 && args[0] == "finish" {
		return finish()
	}
	if len(args) == 1 && args[0] == checkpoint.VersionCommand {
		_, err := fmt.Fprintln(output, checkpoint.FormatVersion)
		return err
	}
	if len(args) == 3 && args[0] == "init-login" && args[1] == "--file" {
		return initLogin(args[2], nativeUID, nativeGID)
	}
	if len(args) == 3 && args[0] == checkpoint.KeepCommand && args[1] == "--deadline" {
		until, err := deadline.Parse(args[2])
		if err != nil {
			return err
		}
		return keep(until)
	}
	if len(args) == 3 && args[0] == "hold" && args[1] == "--deadline" {
		until, err := deadline.Parse(args[2])
		if err != nil {
			return err
		}
		return hold(until)
	}
	c, err := parseCommand(args[0], args[1:])
	if err != nil {
		return err
	}
	// A try that takes over from this one asks it to end (takeOver).
	stop, unstop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer unstop()
	ctx, cancel := context.WithTimeout(stop, c.timeout)
	defer cancel()
	// Ending the command that a placement ran doesn't end this process, so it must end
	// by itself whatever it hangs in.
	defer time.AfterFunc(c.timeout+hangGrace, func() { os.Exit(c.tooLong(args, os.Stderr)) }).Stop()
	switch args[0] {
	case checkpoint.PrepareCommand:
		return c.prepare(ctx, input, output)
	case checkpoint.CaptureCommand:
		return c.capture(ctx, output)
	case checkpoint.CheckCommand:
		return c.check(ctx, output)
	case checkpoint.AdoptCommand:
		return c.adopt()
	case "restore":
		return c.restore(ctx, input)
	default:
		return fmt.Errorf("unsupported checkpoint operation")
	}
}

// tooLong ends a command that hangs past its time: it notes the part it was in, gives
// back the modes of what it opened, says so and returns the exit code.
func (c command) tooLong(args []string, stderr io.Writer) int {
	if args[0] == checkpoint.CaptureCommand {
		c.notes.fail(true, c.Hurried)
	}
	workspace.PutBackModes()
	_, _ = fmt.Fprintln(stderr, checkpoint.HelperFailurePrefix, "it took too long")
	return exitCode(args, checkpoint.ErrTryAgain)
}

type command struct {
	checkpoint.Selection
	target, digest string
	limit          int64
	timeout        time.Duration
	notes          *notes
}

func parseCommand(operation string, args []string) (command, error) {
	flags := flag.NewFlagSet(operation, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	kind := flags.String("harness", "", "the managed harness")
	home := flags.String("home", "", "the stopped agent's home")
	repository := flags.String("workspace", "", "the stopped agent's Git workspace")
	thread := flags.String("thread", "", "the conversation that was open, if any")
	proven := flags.Bool("proven", false, "refuse a conversation whose last turn didn't end, as a task's")
	newest := flags.Bool("newest", false, "open the conversation written last, and --thread only when there is none")
	target := flags.String("destination", "", "the directory to restore to, which must not exist")
	digest := flags.String("sha256", "", "the digest of the saved session to restore")
	limit := flags.Int64("max-bytes", 64<<20, "the most that a saved session may hold, before compression")
	packed := flags.Int64("max-packed", 0, "the most that a capture's saved file may hold; 0 leaves it to --max-bytes")
	usual := restoreTimeout
	if operation == checkpoint.CaptureCommand {
		usual = checkpoint.CaptureTimeout
	}
	hurried := flags.Bool("hurried", false, "there is no time for another try that is as long")
	timeout := flags.Duration("timeout", usual, "the longest that the operation may take")
	var ignored selections
	flags.Var(&ignored, "include-ignored", "an ignored file to save as well; repeatable")
	if err := flags.Parse(args); err != nil {
		return command{}, err
	}
	if flags.NArg() != 0 || *limit <= 0 || *limit > maxLimit || *packed < 0 || *packed > maxLimit ||
		*packed != 0 && operation != checkpoint.CaptureCommand || *timeout <= 0 || *timeout > time.Hour {
		return command{}, fmt.Errorf("invalid checkpoint limits or arguments")
	}
	return command{Selection: checkpoint.Selection{Harness: harness.NativeKind(*kind), Home: *home, Workspace: *repository,
		Thread: *thread, Proven: *proven, Newest: *newest, IncludeIgnored: ignored, Hurried: *hurried, Packed: *packed},
		target: *target, digest: *digest, limit: *limit, timeout: *timeout, notes: &notes{}}, nil
}

// maxLimit is the largest volume that a session can have.
const maxLimit = checkpoint.MaxRoom

// hangGrace is how long after its time a command that does not end is ended.
const hangGrace = 10 * time.Second

// restoreTimeout is much longer than a capture's, so that what could be saved can also
// be restored: Git takes about twice as long for it, and this machine can be slower.
const restoreTimeout = 30 * time.Minute

// captures reports an option that only a capture takes.
func (c command) captures() bool {
	return c.Home != "" || c.Workspace != "" || c.Thread != "" || c.Proven || len(c.IncludeIgnored) != 0
}

func (c command) prepare(ctx context.Context, input io.Reader, output io.Writer) error {
	if c.captures() || c.target != "" || c.digest == "" || c.Harness.Validate() != nil {
		return fmt.Errorf("prepare requires only a harness, a digest and limits")
	}
	r, err := checkpoint.NewReader(input, c.limit)
	if err != nil {
		return err
	}
	defer r.Close()
	if err = prepare(ctx, r, c.Harness, c.digest, output); err != nil {
		return err
	}
	// An acknowledged restore that is repeated reads nothing more itself.
	_, err = io.Copy(io.Discard, input)
	return err
}

// adopt takes over the acknowledged restore of a helper that ended, whose volume this
// helper has: the placement saw that restore acknowledged, and names it.
// errNothingToTakeOver is a volume without the restored pair: what was on it ended
// with the containers that mounted it, or something else stands in its place.
var errNothingToTakeOver = errors.New("checkpoint helper has no restored pair to take over")

func (c command) adopt() error {
	if c.Home != "" || c.Workspace != "" || c.Proven || len(c.IncludeIgnored) != 0 || c.target != "" || c.digest == "" ||
		c.Harness.Validate() != nil {
		return fmt.Errorf("adopt requires only a harness, a digest and the thread")
	}
	meta := checkpoint.Acknowledgement{Harness: c.Harness, ThreadID: c.Thread, SHA256: c.digest}
	r, ok, err := readReceipt()
	switch {
	case err != nil:
		return err
	case ok && r.Stage == stageRestored && r.Metadata.Harness == meta.Harness && r.Metadata.SHA256 == meta.SHA256:
		return nil
	case ok:
		return errors.New("checkpoint helper restore intent conflicts")
	}
	// The agent may have changed the modes of what it worked in, so only that the pair
	// is there, as directories and not links, is checked.
	directory, err := harness.NativeDirectory(c.Harness)
	if err != nil {
		return err
	}
	// Anything else than the pair of folders, a link or a file in its place or a part
	// missing, is a volume this helper can never save from.
	pair := []string{helperTarget, filepath.Join(helperTarget, directory), filepath.Join(helperTarget, "workspace")}
	for _, path := range pair {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return fmt.Errorf("%w: %s is not a folder", errNothingToTakeOver, path)
		}
	}
	return writeReceipt(restoreReceipt{Stage: stageRestored, Metadata: meta})
}

func (c command) capture(ctx context.Context, output io.Writer) error {
	if c.Home == "" || c.Workspace == "" || c.target != "" || c.digest != "" || c.Harness.Validate() != nil {
		return fmt.Errorf("capture requires a harness, its home and its workspace")
	}
	if err := requireRestored(); err != nil {
		return err
	}
	lock, killed, err := takeOver(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = privatefs.UnlockClose(lock) }()
	if err = c.notes.read(killed); err != nil {
		return err
	}
	c.Skip, c.Failed, c.Begin = c.notes.skipped, c.notes.failed, c.notes.begin
	out, start := &watchedWriter{to: output}, time.Now()
	_, err = checkpoint.Capture(ctx, out, c.Selection, c.limit)
	unread := checkpoint.Unread(err)
	switch {
	case err == nil, errors.Is(err, checkpoint.ErrStateRefused), errors.Is(ctx.Err(), context.Canceled), out.failed:
		// None of that is a part's: a later capture that waited for this one to end has
		// asked it to, or nobody reads what it writes.
		c.notes.end()
		return err
	case errors.Is(err, context.DeadlineExceeded) && 2*out.blocked >= time.Since(start):
		// What reads it is the slower, which says nothing of the part; another try may be quicker.
		c.notes.end()
	case unread != "" && ctx.Err() == nil:
		c.notes.skip(unread)
	default:
		c.notes.fail(errors.Is(err, context.DeadlineExceeded), c.Hurried)
	}
	return errors.Join(err, checkpoint.ErrTryAgain)
}

// watchedWriter remembers that a write failed, and how long writes waited for the reader.
type watchedWriter struct {
	to      io.Writer
	failed  bool
	blocked time.Duration
}

func (w *watchedWriter) Write(data []byte) (int, error) {
	start := time.Now()
	n, err := w.to.Write(data)
	w.blocked += time.Since(start)
	w.failed = w.failed || err != nil
	return n, err
}

// check changes nothing, and an agent that is still at work can change what it reads.
func (c command) check(ctx context.Context, output io.Writer) error {
	if c.Workspace == "" || c.target != "" || c.digest != "" {
		return fmt.Errorf("check requires a workspace")
	}
	omitted, err := checkpoint.CheckWorkspace(ctx, c.Selection, c.limit)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(omitted)
}

func (c command) restore(ctx context.Context, input io.Reader) error {
	if c.target == "" || c.captures() || c.Harness.Validate() != nil {
		return fmt.Errorf("restore requires a harness, an absent destination and limits")
	}
	r, err := checkpoint.NewReader(input, c.limit)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Restore(ctx, c.Harness, c.target, c.digest)
}

// keep holds the volume that its container mounts, read-only, and does nothing else,
// until its deadline or until it is told to end. The volume is memory, which only a
// container that mounts it keeps, so this one keeps it while the agent is stopped and
// the helper saves: a helper that ends then can be replaced (ADR 0020).
func keep(until deadline.Deadline) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	return keepUntil(ctx, until)
}

// keepUntil waits until ctx ends or until passes. A visit with no deadline has a
// holder that only its stop ends.
func keepUntil(ctx context.Context, until deadline.Deadline) error {
	if until.Passed(time.Now()) {
		return errors.New("checkpoint holder deadline expired")
	}
	var passed <-chan time.Time
	if left, ok := until.Remaining(time.Now()); ok {
		passed = time.After(left)
	}
	select {
	case <-ctx.Done():
	case <-passed:
	}
	return nil
}
