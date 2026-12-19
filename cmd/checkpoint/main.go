// Command checkpoint is a fixed-purpose trusted placement helper. It transfers
// continuity bytes only; the placement service owns process fencing, admission,
// transport authentication, quota-backed staging and activation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/workspace"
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
	if len(os.Args) > 1 && (captures(os.Args[1]) || os.Args[1] == checkStopped) {
		// Make room: what one before it left is of no use to anyone.
		workspace.RemoveScratch(scratch)
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, checkpoint.HelperFailurePrefix, err)
		os.Exit(exitCode(os.Args[1:], err))
	}
}

// The commands that capture a fenced visit, and the one that checks whether it
// could be. A helper older than the last three fails them with 1, as any
// unknown command.
const (
	// captureStopped captures its checkpoint.
	captureStopped = "capture-stopped"
	// captureInterrupted captures its checkpoint when its final turn may lack
	// its end: --unended-turn names which.
	captureInterrupted = "capture-interrupted"
	// captureFiles captures its Git workspace alone.
	captureFiles = "capture-files"
	// checkStopped says, before a stop ends the harness, what the stop's capture
	// would find.
	checkStopped = "check-stopped"
)

// captures reports a command that captures a fenced visit.
func captures(command string) bool {
	return command == captureStopped || command == captureInterrupted || command == captureFiles
}

// exitCode is the code the helper ends with after err. Only a capture
// says why it failed (checkpoint.ExitStateRefused or ExitCaptureFailed),
// because only its failure decides what a stop keeps; every other command
// fails with 1, as every command of an older helper does.
func exitCode(args []string, err error) int {
	switch {
	case err == nil:
		return 0
	case len(args) > 0 && captures(args[0]):
		return checkpoint.CaptureExitCode(err)
	}
	return 1
}

func run(args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("capture-stopped or restore is required")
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
	case "prepare":
		return c.prepare(ctx, input, output)
	case "prepare-workspace":
		return c.prepareWorkspace(ctx, input, output)
	case captureStopped, captureInterrupted:
		if (c.unended != "") != (args[0] == captureInterrupted) {
			return fmt.Errorf("only capture-interrupted names an unended turn")
		}
		return c.capture(ctx, output)
	case captureFiles:
		return c.captureFiles(ctx, output)
	case checkStopped:
		return c.check(ctx, output)
	case "restore":
		return c.restore(ctx, input)
	default:
		return fmt.Errorf("unsupported checkpoint operation")
	}
}

// scratch is where a capture may copy Git's objects: the helper's own /tmp,
// which holds only 16 MiB, and then the session's volume. No agent is left
// during a capture that could change the copy there.
var scratch = []string{os.TempDir(), filepath.Dir(helperTarget)}

type command struct {
	kind                                           harness.NativeKind
	home, repository, thread, instructions, target string
	limit                                          int64
	timeout                                        time.Duration
	ignored                                        selections
	unended                                        harness.UnendedTurn
	most                                           int64
}

func parseCommand(operation string, args []string) (command, error) {
	flags := flag.NewFlagSet(operation, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	kind := flags.String("harness", "", "explicit native harness")
	home := flags.String("home", "", "source Codex home after writer fencing")
	repository := flags.String("workspace", "", "source Git workspace after writer fencing")
	thread := flags.String("thread", "", "exact native UUID")
	instructions := flags.String("instruction-digest", "", "trusted approved instruction digest for managed admission")
	target := flags.String("destination", "", "absent inert destination directory")
	unended := flags.String("unended-turn", "", "final turn that may lack its end: an ID, or * for any")
	limit := flags.Int64("max-bytes", 64<<20, "maximum encoded checkpoint bytes")
	timeout := flags.Duration("timeout", time.Minute, "maximum checkpoint operation duration")
	most := flags.Int64("most-bytes", 0, "highest limit a person can set, for check-stopped")
	var ignored selections
	flags.Var(&ignored, "include-ignored", "individual ignored file explicitly selected for transfer; repeatable")
	if err := flags.Parse(args); err != nil {
		return command{}, err
	}
	if flags.NArg() != 0 || *limit <= 0 || *limit > 1<<30 || *timeout <= 0 || *timeout > 10*time.Minute ||
		(operation == checkStopped) != (*most != 0) || *most < 0 || *most > 1<<30 {
		return command{}, fmt.Errorf("invalid checkpoint limits or arguments")
	}
	return command{harness.NativeKind(*kind), *home, *repository, *thread, *instructions,
		*target, *limit, *timeout, ignored, harness.UnendedTurn(*unended), *most}, nil
}

func (c command) fixedDestination() bool {
	return c.target == "" && c.home == "" && c.repository == "" && c.thread == "" && len(c.ignored) == 0
}
func (c command) read(input io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(input, c.limit+1))
}
func (c command) prepare(ctx context.Context, input io.Reader, output io.Writer) error {
	if !c.fixedDestination() || c.instructions == "" || c.kind.Validate() != nil {
		return fmt.Errorf("prepare requires only limits and independently trusted instruction digest")
	}
	data, err := c.read(input)
	if err != nil {
		return err
	}
	if err = checkpoint.ValidateContinuity(data, c.kind, c.instructions, c.limit); err != nil {
		return err
	}
	return prepare(ctx, data, c.limit, output)
}
func (c command) prepareWorkspace(ctx context.Context, input io.Reader, output io.Writer) error {
	if !c.fixedDestination() || c.instructions != "" || c.kind.Validate() != nil {
		return fmt.Errorf("prepare-workspace requires only fixed destination and limits")
	}
	data, err := c.read(input)
	if err != nil {
		return err
	}
	return prepareWorkspace(ctx, c.kind, data, c.limit, output)
}
func (c command) capture(ctx context.Context, output io.Writer) error {
	if c.home == "" || c.repository == "" || c.thread == "" || c.target != "" || c.kind.Validate() != nil {
		return fmt.Errorf("capture requires source home, workspace and thread")
	}
	if err := requireRestored(); err != nil {
		return err
	}
	data, _, err := checkpoint.CaptureInterrupted(ctx, c.kind, c.home, c.repository, c.thread, c.unended,
		c.ignored, c.limit, scratch...)
	if err != nil {
		return err
	}
	if c.instructions != "" {
		if err = checkpoint.ValidateContinuity(data, c.kind, c.instructions, c.limit); err != nil {
			return checkpoint.RefuseState(err)
		}
	}
	_, err = io.Copy(output, bytes.NewReader(data))
	return err
}

func (c command) captureFiles(ctx context.Context, output io.Writer) error {
	if c.repository == "" || c.home != "" || c.thread != "" || c.target != "" || c.unended != "" {
		return fmt.Errorf("capture-files requires only the source workspace and limits")
	}
	if err := requireRestored(); err != nil {
		return err
	}
	data, err := checkpoint.CaptureFiles(ctx, c.repository, c.ignored, c.limit, scratch...)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, bytes.NewReader(data))
	return err
}

func (c command) check(ctx context.Context, output io.Writer) error {
	if c.home == "" || c.repository == "" || c.thread == "" || c.target != "" || c.kind.Validate() != nil {
		return fmt.Errorf("check requires source home, workspace and thread")
	}
	if err := requireRestored(); err != nil {
		return err
	}
	fit, err := checkpoint.Check(ctx, checkpoint.Selection{Harness: c.kind, Home: c.home, Workspace: c.repository,
		Thread: c.thread, Unended: c.unended, IncludeIgnored: c.ignored, InstructionDigest: c.instructions,
		Scratch: scratch}, c.limit, c.most)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(fit)
}
func (c command) restore(ctx context.Context, input io.Reader) error {
	if c.target == "" || c.home != "" || c.repository != "" || c.thread != "" ||
		len(c.ignored) != 0 || c.instructions != "" || c.kind != "" {
		return fmt.Errorf("restore requires only an absent destination and limits")
	}
	data, err := c.read(input)
	if err != nil {
		return err
	}
	_, err = checkpoint.Restore(ctx, data, c.target, c.limit)
	return err
}
