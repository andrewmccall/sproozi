// Command sproozi runs coding agents in isolated containers, and runs the
// background service that owns them on this machine.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"golang.org/x/term"
)

// goos names the platform; tests may not change it.
var goos = runtime.GOOS

func main() {
	os.Exit(cli(os.Args[1:], os.Stdout, os.Stderr))
}

// cli runs one command line and returns its exit status: 0 on success, 2 for
// a command line that cannot run as written, 1 for any other failure.
func cli(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printTopUsage(stderr)
		return 2
	}
	args = commandFirst(args)
	err := run(args, stdout)
	if err == nil {
		return 0
	}
	code := 1
	if _, ok := errors.AsType[*usageError](err); ok {
		code = 2
	}
	if wantsJSON(args) {
		writeJSONError(err, code, stderr)
		return code
	}
	_, _ = fmt.Fprintln(plainWriter{stderr}, "error:", explain(err))
	return code
}

// writeJSONError writes err as JSON.
func writeJSONError(err error, code int, stderr io.Writer) {
	message, next := advice(explain(err))
	_ = newJSONEncoder(stderr).Encode(struct {
		Error    string `json:"error"`
		Next     string `json:"next,omitempty"`
		ExitCode int    `json:"exitCode"`
	}{message, strings.TrimPrefix(next, "next: "), code})
}

// advice splits an error into what happened and what to do next, which follows the first
// "; " of its last line: a list above it can hold "; " too.
func advice(text string) (message, next string) {
	last := strings.LastIndexByte(text, '\n') + 1
	before, after, found := strings.Cut(text[last:], "; ")
	if !found {
		return text, ""
	}
	return text[:last] + before, after
}

// commandFirst moves flags given before the command, as in "sproozi --json
// ls", after it, where the command parses them.
func commandFirst(args []string) []string {
	if !strings.HasPrefix(args[0], "-") || helpRequested(args[0]) || versionRequested(args[0]) {
		return args
	}
	names := commandNames()
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if slices.Contains(names, arg) {
			return append(append([]string{arg}, args[:i]...), args[i+1:]...)
		}
	}
	return args
}

func versionRequested(arg string) bool { return arg == "-v" || arg == "--version" }

// jsonFlag asks for JSON instead of text.
const jsonFlag = "--json"

// wantsJSON reports --json among Sproozi's own arguments.
func wantsJSON(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == jsonFlag || arg == "-json" {
			return true
		}
	}
	return false
}

func run(args []string, stdout io.Writer) error {
	switch {
	case versionRequested(args[0]):
		args = append([]string{cmdVersion}, args[1:]...)
	case helpRequested(args[0]):
		printTopUsage(stdout)
		return nil
	case args[0] == cmdHelp:
		return help(args[1:], stdout)
	}
	q, err := parse(args)
	if errors.Is(err, errHelp) {
		q.cmd.printUsage(stdout)
		return nil
	}
	if err != nil {
		return err
	}
	q.out = stdout
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return q.dispatch(ctx)
}

// help prints the top-level help or one command's.
func help(topics []string, out io.Writer) error {
	switch len(topics) {
	case 0:
		printTopUsage(out)
		return nil
	case 1:
		if topics[0] == "help" {
			// help is handled before the command table; describe it here
			// rather than suggest the name the user just typed.
			_, _ = fmt.Fprintln(out, "Usage: sproozi help [command]\n\nShow all commands, or one command's usage and flags.")
			return nil
		}
		c, ok := findCommand(topics[0])
		if !ok {
			return unknownCommand(topics[0])
		}
		c.printUsage(out)
		return nil
	}
	return usagef("help takes one command name")
}

func (q *options) dispatch(ctx context.Context) error {
	switch q.action() {
	case cmdVersion:
		return q.version()
	case cmdInit:
		return q.initLocal(ctx)
	case cmdImages:
		if q.verb == verbBuild {
			return q.buildImages(ctx)
		}
		return q.maintain(ctx)
	case cmdDoctor, cmdCredentials, cmdCertificates:
		return q.maintain(ctx)
	case cmdService:
		if q.verb == verbRun {
			return q.serve(ctx)
		}
		return q.maintain(ctx)
	case cmdSessions:
		return q.sessions(ctx)
	case cmdRun:
		if q.cluster {
			return q.submitRemote(ctx)
		}
	}
	return q.session(ctx)
}

// serve runs the service in the foreground for "service run".
func (q *options) serve(ctx context.Context) error {
	path, err := q.config()
	if err != nil {
		return err
	}
	service, err := openCurrent(path, func(fixed home.Config) (*home.Service, error) {
		if err := serveReady(path, fixed); err != nil {
			return nil, err
		}
		// Open saves the local placement settings, so check Docker first: a failed
		// check must not record settings the operator is about to correct.
		if err := home.CheckDocker(ctx, fixed); err != nil {
			return nil, err
		}
		// A port in use would otherwise fail only after Open had created a new
		// state directory. A service already serving it is named as such.
		if err := home.CheckListen(ctx, fixed); err != nil {
			return nil, err
		}
		return home.Open(fixed, plainStderr())
	})
	if err != nil {
		return err
	}
	defer func() { _ = service.Close() }()
	return service.Serve(ctx)
}

// openCurrent opens the service on the configuration at path. Setup changes
// the agent image only while it holds the state directory, which an open
// service does, so a configuration that changed between reading it and
// opening is opened again instead of serving the earlier image.
func openCurrent[S io.Closer](path string, open func(home.Config) (S, error)) (S, error) {
	var none S
	fixed, err := readConfig(path)
	if err != nil {
		return none, err
	}
	for {
		service, err := open(fixed)
		if err != nil {
			return none, err
		}
		saved, err := readConfig(path)
		if err == nil && reflect.DeepEqual(saved, fixed) {
			return service, nil
		}
		if err = errors.Join(err, service.Close()); err != nil {
			return none, err
		}
		fixed = saved
	}
}

// errNoTerminal explains why attach cannot run: the agent's terminal needs an
// interactive terminal on standard input.
var errNoTerminal = errors.New("attach needs an interactive terminal, and standard input is not one; " +
	"run it from a terminal, where Ctrl-] detaches")

func attach(ctx context.Context, socket, id string, allowClipboard bool) error {
	return attachTerminal(ctx, id, "", allowClipboard, func(ctx context.Context, input io.Reader, output io.Writer,
		sizes <-chan home.TerminalSize, attached func()) error {
		return home.AttachTerminalNotify(ctx, socket, id, input, output, sizes, attached)
	})
}

// attachment carries the user's terminal to one session's agent until Ctrl-]
// detaches or the attachment ends: this machine's service, or a cluster's
// remote executor. It calls attached once the session accepted it.
type attachment func(ctx context.Context, input io.Reader, output io.Writer, sizes <-chan home.TerminalSize,
	attached func()) error

// attachTerminal puts the user's terminal in raw mode, follows its size and
// runs connect on it, passing the session's output through a terminalFilter
// that drops clipboard sequences (allowClipboard passes writes). Afterwards it
// restores the terminal and names the session's next commands, followed by
// flags, such as --cluster.
func attachTerminal(ctx context.Context, id, flags string, allowClipboard bool, connect attachment) error {
	sizes := make(chan home.TerminalSize, 1)
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return errNoTerminal
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	// Every way out of attach, a panic included, runs restore once. The
	// session's output reaches the terminal only after it accepted the
	// attachment, so only then are its modes reset.
	accepted := false
	screen := &terminalFilter{out: os.Stdout, allowClipboard: allowClipboard}
	var once sync.Once
	restore := func() {
		once.Do(func() {
			if accepted {
				resetTerminal(fd, screen.alternateScreen)
			}
			_ = term.Restore(fd, state)
		})
	}
	defer restore()
	var last home.TerminalSize
	update := func() {
		columns, rows, err := terminalSize(fd)
		if err == nil && columns > 0 && rows > 0 && columns <= 65535 && rows <= 65535 {
			size := home.TerminalSize{Rows: uint16(rows), Columns: uint16(columns)}
			if size == last {
				return
			}
			select {
			case sizes <- size:
				last = size
			default:
			}
		}
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	stopResize := watchResize(run, update)
	defer stopResize()
	err = connect(run, os.Stdin, screen, sizes, func() {
		accepted = true
		// The terminal is raw, so the line ends in CR LF.
		_, _ = fmt.Fprint(os.Stderr, "Attached to the agent's terminal; Ctrl-] detaches\r\n")
	})
	restore()
	// Name the session and the next commands below the cursor.
	switch {
	case err == nil:
		// The person left, and the agent still runs.
		_, _ = fmt.Fprintln(plainStderr(), detachedLine(id, flags))
	case errors.Is(err, home.ErrTerminalClosed):
		_, _ = fmt.Fprintln(plainStderr(), closedLine(id, flags))
		return nil
	}
	return err
}

// resetTerminal returns a terminal the session drew on to a plain shell,
// while it is still raw, so it echoes no focus or mouse report that arrives
// before the reset takes effect. It leaves the alternate screen only when the
// session's output left the terminal on it (alternate is the mode that
// switched it, or 0), then writes terminalReset and discards terminal input
// still pending, such as a reply to the agent's last query, so none of it
// reaches the user's shell.
func resetTerminal(fd, alternate int) {
	reset := terminalReset
	if alternate != 0 {
		reset = fmt.Sprintf("\x1b[?%dl", alternate) + reset
	}
	_, _ = io.WriteString(os.Stdout, reset)
	discardInput(fd)
}

// terminalReset ends synchronized output; turns off focus reporting, every
// mouse mode and encoding, bracketed paste, application cursor keys and
// keypad, and enhanced keyboards (the whole kitty keyboard stack and
// modifyOtherKeys); shows the cursor; resets colours; and clears below a new
// line, so nothing the agent drew shows through what follows. Each part is
// harmless on a terminal that never had the mode on.
const terminalReset = "\x1b[?2026l" +
	"\x1b[?1004l" +
	"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l" +
	"\x1b[?2004l" +
	"\x1b[?1l\x1b[?66l\x1b>" +
	"\x1b[<99u\x1b[>4m" +
	"\x1b[?25h\x1b[0m" +
	"\r\n\x1b[J"

// closedLine is detachedLine for a terminal that closed by itself, nearly always
// because the agent ended, which attach can't go back to.
func closedLine(id, flags string) string {
	short := strings.TrimSpace(shortID(id) + " " + flags)
	return fmt.Sprintf("Session %s closed its terminal, as it does when the agent ends. Continue it: sproozi resume %s   "+
		"See its state: sproozi status %s   List: %s", id, short, short, strings.TrimSpace("sproozi ls "+flags))
}

// detachedLine names the session and the next commands after its person
// detaches; flags, when set, follow the session in each command.
func detachedLine(id, flags string) string {
	short := strings.TrimSpace(shortID(id) + " " + flags)
	return fmt.Sprintf("Left session %s. Back to it: sproozi attach %s   Stop it: sproozi stop %s   List: %s",
		id, short, short, strings.TrimSpace("sproozi ls "+flags))
}
