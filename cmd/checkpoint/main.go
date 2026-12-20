// Command checkpoint is a fixed-purpose trusted placement helper. It transfers
// continuity bytes only; the placement service owns process fencing, admission,
// transport authentication, quota-backed staging and activation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
)

type selections []string

func (s *selections) String() string { return fmt.Sprint([]string(*s)) }
func (s *selections) Set(value string) error {
	*s = append(*s, value)
	return nil
}

// memoryLimit is what a command's own heap may grow to before it is collected
// harder. The placements give the helper 512 MiB by default, which must also
// hold Git. It is soft, so a command that needs more still gets it.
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
	if len(args) == 3 && args[0] == "init-login" && args[1] == "--file" {
		return initLogin(args[2], nativeUID, nativeGID)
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
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	switch args[0] {
	case checkpoint.PrepareCommand:
		return c.prepare(ctx, input, output)
	case checkpoint.CaptureCommand:
		return c.capture(ctx, output)
	case "restore":
		return c.restore(ctx, input)
	default:
		return fmt.Errorf("unsupported checkpoint operation")
	}
}

type command struct {
	checkpoint.Selection
	target, digest string
	limit          int64
	timeout        time.Duration
}

func parseCommand(operation string, args []string) (command, error) {
	flags := flag.NewFlagSet(operation, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	kind := flags.String("harness", "", "the managed harness")
	home := flags.String("home", "", "the stopped agent's home")
	repository := flags.String("workspace", "", "the stopped agent's Git workspace")
	thread := flags.String("thread", "", "the conversation that was open, if any")
	proven := flags.Bool("proven", false, "refuse a conversation whose last turn didn't end, as a task's")
	target := flags.String("destination", "", "the directory to restore to, which must not exist")
	digest := flags.String("sha256", "", "the digest of the saved session to restore")
	limit := flags.Int64("max-bytes", 64<<20, "the most that a saved session may hold, before compression")
	timeout := flags.Duration("timeout", defaultTimeout, "the longest that the operation may take")
	var ignored selections
	flags.Var(&ignored, "include-ignored", "an ignored file to save as well; repeatable")
	if err := flags.Parse(args); err != nil {
		return command{}, err
	}
	if flags.NArg() != 0 || *limit <= 0 || *limit > maxLimit || *timeout <= 0 || *timeout > time.Hour {
		return command{}, fmt.Errorf("invalid checkpoint limits or arguments")
	}
	return command{Selection: checkpoint.Selection{Harness: harness.NativeKind(*kind), Home: *home, Workspace: *repository,
		Thread: *thread, Proven: *proven, IncludeIgnored: ignored},
		target: *target, digest: *digest, limit: *limit, timeout: *timeout}, nil
}

// maxLimit is the largest volume that a session can have.
const maxLimit = 4 << 30

// defaultTimeout leaves time for a full volume on a busy machine. A placement bounds
// the command itself.
const defaultTimeout = 10 * time.Minute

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

func (c command) capture(ctx context.Context, output io.Writer) error {
	if c.Home == "" || c.Workspace == "" || c.target != "" || c.digest != "" || c.Harness.Validate() != nil {
		return fmt.Errorf("capture requires a harness, its home and its workspace")
	}
	if err := requireRestored(); err != nil {
		return err
	}
	var err error
	if c.Skip, err = skipped(); err != nil {
		return err
	}
	_, err = checkpoint.Capture(ctx, output, c.Selection, c.limit)
	if changed, ok := errors.AsType[*checkpoint.ChatChanged](err); ok {
		return errors.Join(err, skip(append(c.Skip, changed.Path)))
	}
	return err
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
