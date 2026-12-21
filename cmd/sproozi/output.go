package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/deadline"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/work"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// localName is the one name for this machine in commands and output.
const localName = "local"

// serviceOwnership is the service's own name for sessions this machine owns.
const serviceOwnership = "home"

// phaseCancelled is the phase of a session whose cancellation finished. Remote
// work reports the same word.
const phaseCancelled = string(session.PhaseCancelled)

// livePhase reports a listed phase, from this machine or a remote executor,
// in which the session's deadline still applies. Both owners report the
// coordinator's phases (ADR 0057).
func livePhase(phase string) bool { return session.Phase(phase).Live() }

// plainWriter is the way to the user's terminal for every line the CLI prints
// for a person, outside attach and help. Such a line can carry text a sandbox
// controls, such as a task's result or what a stop waits for, so a control
// character in it, which a terminal could act on, becomes "?". Newline and tab
// pass, and CR LF becomes a newline. JSON goes through newJSONEncoder instead,
// which keeps the text.
type plainWriter struct{ w io.Writer }

func (p plainWriter) Write(b []byte) (int, error) {
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return '?'
		}
		return r
	}, strings.ReplaceAll(string(b), "\r\n", "\n"))
	if _, err := io.WriteString(p.w, text); err != nil {
		return 0, err
	}
	return len(b), nil
}

// plain is standard output for text a person reads.
func (q *options) plain() io.Writer { return plainWriter{q.out} }

// plainStderr is standard error for text a person reads.
func plainStderr() io.Writer { return plainWriter{os.Stderr} }

// newJSONEncoder is how the CLI writes JSON, which can also reach a terminal.
// encoding/json escapes the C0 controls, and the writer under it DEL and the
// C1 controls, so a document holds no control character but its own newlines
// and decodes to the same values.
func newJSONEncoder(w io.Writer) *json.Encoder { return json.NewEncoder(jsonWriter{w}) }

type jsonWriter struct{ w io.Writer }

func (j jsonWriter) Write(b []byte) (int, error) {
	if _, err := jsonControls.WriteString(j.w, string(b)); err != nil {
		return 0, err
	}
	return len(b), nil
}

// jsonControls escapes U+007F to U+009F, which JSON allows only in strings.
var jsonControls = func() *strings.Replacer {
	var pairs []string
	for r := rune(0x7f); r <= 0x9f; r++ {
		pairs = append(pairs, string(r), fmt.Sprintf(`\u%04x`, r))
	}
	return strings.NewReplacer(pairs...)
}()

// writeJSON prints one indented JSON document.
func writeJSON(w io.Writer, v any) error {
	encoder := newJSONEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(v)
}

// shortID is the start of a session ID that commands accept and lists show.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// localPlacement reports a placement name that means this machine.
func (q *options) localPlacement(name string) bool {
	if name == q.fixed.Local.Name || name == localName || strings.HasPrefix(name, localName+"-") {
		return true
	}
	return slices.ContainsFunc(q.fixed.Harnesses, func(h home.LocalHarness) bool { return h.Name == name })
}

// publicStatus names this machine "local" wherever the service uses its own
// names for it.
func (q *options) publicStatus(s home.Status) home.Status {
	if s.Ownership == serviceOwnership {
		s.Ownership = localName
	}
	if q.localPlacement(s.Placement) {
		s.Placement = localName
	}
	return s
}

// printStatus prints a session command's result.
func (q *options) printStatus(s home.Status) error {
	s = q.publicStatus(s)
	if q.json {
		return writeJSON(q.out, s)
	}
	_, err := fmt.Fprintln(q.plain(), statusText(q.action(), s, q.detach))
	return err
}

// clusterUnknownText is what rm can't tell of a session whose journal is lost. The
// cluster's own list holds only what it owns, not a session moved to it.
func clusterUnknownText(execution string) string {
	text := "Sproozi can't tell whether the session also runs in a cluster, because the file that " +
		"would say so is lost. If you moved it to one, it keeps running there, and \"sproozi ls --cluster\" doesn't list " +
		"it: it lists only sessions the cluster owns. To look, run " +
		"\"kubectl get agentruns -A\" for a run whose name starts with session-"
	if execution != "" {
		text += "; the session's execution is " + execution
	}
	return text + "."
}

// damagedText says what is wrong with a damaged session and the way out.
func damagedText(id, phase, problem, next string) string {
	if phase == string(home.PhaseUnusable) {
		text := fmt.Sprintf("Session %s can't be used now: %s\nIts work is kept.", id, problem)
		if next == "" {
			return text + " Correct that, then try again."
		}
		return text + " To use or remove it: " + next
	}
	if phase == string(home.PhaseNeedsUpdate) {
		return fmt.Sprintf("Session %s needs a newer Sproozi: %s\nIts work is kept. To use or remove it: %s",
			id, problem, next)
	}
	return fmt.Sprintf("Session %s is damaged: %s\nDelete it and what is left of its work with: %s", id, problem, next)
}

// stoppedText says how a stopped session ended and how to continue it.
func stoppedText(s home.Status, left string) string {
	id, short := s.ID, shortID(s.ID)
	if s.Exit != nil && s.Exit.Deadline {
		return fmt.Sprintf("Session %s had already stopped at its deadline.%s\n"+
			"Continue it with: sproozi resume %s", id, left, short)
	}
	if s.Exit.Failed() && !s.Exit.Stopped() {
		return fmt.Sprintf("Session %s had already stopped: its agent exited with code %d.%s%s\n"+
			"Continue it with: sproozi resume %s    Delete it with: sproozi rm %s",
			id, s.Exit.Code, exitOutput(s.Exit), left, short, short)
	}
	kept := "; its work is kept"
	if s.Exit != nil && s.Exit.Lost != "" {
		kept = ""
	}
	return fmt.Sprintf("Stopped session %s%s.%s\nContinue it with: sproozi resume %s", id, kept, left, short)
}

// statusText is a line about the session and, where there is one, the next
// command to run.
func statusText(action string, s home.Status, detached bool) string {
	id, short := s.ID, shortID(s.ID)
	if s.Problem != "" {
		if action == cmdRemove {
			text := fmt.Sprintf("Deleted session %s, which was damaged: %s\nThe commits, files and conversation it "+
				"kept on this machine are lost.", id, s.Problem)
			if s.ClusterUnknown {
				text += "\n" + clusterUnknownText(s.ExecutionID)
			}
			return text
		}
		return damagedText(id, s.Phase, s.Problem, s.Next) + remoteUnknownText(short, s.RemoteUnknown)
	}
	left := omittedText(s.Omitted) + chatsText(s.CheckpointInfo)
	switch action {
	case cmdStop:
		return stoppedText(s, savedText(s.Exit, s.CheckpointInfo)+left)
	case cmdCancel:
		return fmt.Sprintf("Cancelled session %s.\nDelete it with: sproozi rm %s", id, short)
	case cmdRemove:
		return fmt.Sprintf("Deleted session %s.", id)
	case cmdMove:
		return fmt.Sprintf("Moved session %s to %s.", id, s.Placement) + left
	case cmdPull:
		return fmt.Sprintf("Pulled session %s to this machine.\nContinue it with: sproozi resume %s", id, short)
	case cmdRun, cmdResume:
		verb := "Started"
		if action == cmdResume {
			verb = "Resumed"
		}
		line := fmt.Sprintf("%s session %s (%s).", verb, id, s.Harness) + left
		if detached {
			line += fmt.Sprintf("\nConnect with: sproozi attach %s    Stop with: sproozi stop %s", short, short)
		}
		return line
	}
	text := describe(id, string(s.Harness), s.Phase, s.Placement, s.Deadline) + left + savedText(s.Exit, s.CheckpointInfo)
	if s.RemoteOn {
		text += "\n" + remoteLine + "sproozi remote " + short + " --off"
	}
	switch {
	case s.Phase == phaseStopping:
		text += unfinishedStopText(s)
	case session.Phase(s.Phase).Starting() && deadline.At(s.Deadline).Passed(time.Now()):
		// resume ends the start or move and continues the session (ADR 0060).
		text += "\nOverdue    its deadline passed before it started"
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s, which ends this start with the work kept; "+
			"if the placement cannot show that nothing runs there, sproozi cancel %s records the cancellation "+
			"and finishes it once the placement can", short, short)
	case s.Exit != nil && s.Exit.Deadline:
		text += "\nStopped    at its deadline (--max-duration, or maxDuration in config.json)"
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s", short)
	case s.Exit.Stopped():
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s", short)
	case s.Exit.Failed():
		text += fmt.Sprintf("\nExited     code %d%s", s.Exit.Code, exitOutput(s.Exit))
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s    Delete it with: sproozi rm %s", short, short)
	case s.Exit != nil && s.Exit.Cause == harness.NativeExitTerminated:
		text += "\nStopped    its container was stopped before the agent finished"
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s", short)
	case s.Exit != nil && s.Exit.Cause == harness.NativeExitFailed:
		text += "\nStopped    forcibly, after a graceful stop failed"
		text += fmt.Sprintf("\nContinue it with: sproozi resume %s", short)
	case s.Exit != nil:
		text += "\nExited     code 0: the agent quit by itself"
	}
	return text
}

// savedText says what an ended visit cut short or could not save.
func savedText(e *session.Exit, c *checkpoint.Metadata) string {
	switch {
	case e == nil:
	case e.Lost == session.LostConversation && c != nil && c.Unopened != nil:
		// chatsText says which, and where it is.
	case e.Lost == session.LostConversation:
		return "\nLost       its conversation since the last save: it could not be found, read or saved. Its files are saved"
	case e.Lost == session.LostAll:
		return "\nLost       its work since the last save, which could not be saved"
	case c != nil && c.Interrupted:
		return "\nUnfinished its last turn, which was still running when the agent ended; " +
			"its files and conversation are saved"
	}
	return ""
}

// chatsText names the chat that was open and can't be opened again, and the chats
// that could not be saved. What a chat is called is the agent's text.
func chatsText(c *checkpoint.Metadata) string {
	if c == nil {
		return ""
	}
	var text strings.Builder
	if c.OnlyOpen {
		text.WriteString("\nNot saved  any other chat than the one saved, as an earlier release's agent image " +
			"saved it: that image keeps one chat, which after /clear or /new may not be the one that was open")
	}
	name := func(f checkpoint.LeftOutFile) string {
		called := cmp.Or(f.Title, f.Chat, f.Path)
		return strconv.Quote(harness.Printable(called, 100))
	}
	if f := c.Unopened; f != nil {
		fmt.Fprintf(&text, "\nNew chat   resume opens a new chat, as the one that was open, %s, can't be opened again: %s",
			name(*f), printable(f.Reason))
		if f.Path != "" && !c.LeftOut.Names(f.Path) {
			fmt.Fprintf(&text, "\n           Its file is kept as it is, below the agent's home: %s",
				strconv.Quote(harness.Printable(f.Path, 200)))
		}
	}
	if c.LeftOut == nil || c.LeftOut.Count == 0 {
		return text.String()
	}
	files := "files"
	if c.LeftOut.Count == 1 {
		files = "file"
	}
	fmt.Fprintf(&text, "\nNot saved  %d chat %s, which resume does not restore", c.LeftOut.Count, files)
	for _, f := range c.LeftOut.Listed {
		fmt.Fprintf(&text, "\n           %s (%s): %s", name(f), sizeText(f.Bytes), printable(f.Reason))
		if f.Path != "" && path.Ext(f.Path) != ".jsonl" {
			fmt.Fprintf(&text, " (%s)", strconv.Quote(harness.Printable(f.Path, 200)))
		}
	}
	if more := c.LeftOut.Count - len(c.LeftOut.Listed); more > 0 {
		fmt.Fprintf(&text, "\n           and %d more", more)
	}
	return text.String()
}

// sizeText is a size for people.
func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d KiB", (n+1023)>>10)
}

// exitOutput indents the last lines an exited agent printed.
func exitOutput(e *session.Exit) string {
	if e.Output == "" {
		return ""
	}
	return "\n           " + strings.ReplaceAll(e.Output, "\n", "\n           ")
}

// omittedText lists the workspace entries the stop that made a session's
// checkpoint left out. They are untrusted text: paths are quoted.
func omittedText(o *workspace.Omissions) string {
	if o == nil || o.Count == 0 {
		return ""
	}
	entries := "entries"
	if o.Count == 1 {
		entries = "entry"
	}
	var text strings.Builder
	fmt.Fprintf(&text, "\nLeft out   %d workspace %s its checkpoint cannot hold, which resume does not restore",
		o.Count, entries)
	for _, e := range o.Listed {
		fmt.Fprintf(&text, "\n           %s: %s", strconv.Quote(e.Path), printable(e.Reason))
	}
	if more := o.Count - len(o.Listed); more > 0 {
		fmt.Fprintf(&text, "\n           and %d more", more)
	}
	return text.String()
}

// unfinishedStopText says what a session's last stop waited for and how to finish
// it. Without a reason, the stop may be running, or the service restarted since.
func unfinishedStopText(s home.Status) string {
	short := shortID(s.ID)
	next := strings.Replace(s.Next, s.ID, short, 1)
	switch {
	case next == "":
		return ""
	case s.Waiting == "":
		return "\n" + stopContinues + next
	}
	return fmt.Sprintf("\nWaiting    for %s\n"+
		"Finish the stop with: %s    Force-stop and discard it with: sproozi cancel %s",
		printable(s.Waiting), next, short)
}

// stopContinues comes before the command that continues a stop, which may still
// be running.
const stopContinues = "If the stop takes long, continue it with: "

// stoppingText is unfinishedStopText for a listed session.
func stoppingText(r catalogueRow) string {
	short := shortID(r.ID)
	next := strings.Replace(r.Next, r.ID, short, 1)
	if r.Waiting == "" {
		return "Session " + short + " is stopping.\n" + stopContinues + next
	}
	return "Session " + short + " is still stopping: " + strings.TrimSuffix(printable(r.Waiting), ".") +
		".\nFinish the stop with: " + next
}

// printable replaces each character of untrusted text that a terminal could
// act on with "?".
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}

// describe is the status summary of a session.
func describe(id, kind, phase, placement string, until time.Time) string {
	lines := []string{"Session    " + id, "Harness    " + kind, "Phase      " + phase}
	if placement != "" {
		lines = append(lines, "Placement  "+placement)
	}
	if ends := deadlineText(phase, until); ends != "-" {
		lines = append(lines, "Deadline   "+ends)
	}
	return strings.Join(lines, "\n")
}

// remoteLine starts the line of a session that may be controlled remotely,
// which ends with the command that switches it off.
const remoteLine = "Remote     on; switch it off with: "

// remoteUnknownText is the line for a session that can't be used and whose remote
// control may be on.
func remoteUnknownText(short string, unknown bool) string {
	if !unknown {
		return ""
	}
	return "\nIts remote control may still be on. Switch it off with: sproozi remote " + short + " --off"
}

// printView prints a cluster's session.
func (q *options) printView(cluster string, v work.View) error {
	if q.json {
		return writeJSON(q.out, v)
	}
	text := describe(v.ID, string(v.Harness), string(v.Phase), cluster, v.Deadline)
	if v.Mode == work.ModeInteractive {
		text += "\nMode       interactive"
	}
	if v.RemoteOn {
		text += "\n" + remoteLine + q.remoteCommand(cmdRemote, v.ID) + " --off"
	}
	if v.Problem != "" {
		text += "\nProblem    " + v.Problem
	}
	text += savedText(v.Exit, v.CheckpointInfo) + chatsText(v.CheckpointInfo)
	if v.Exit.Failed() && !v.Exit.Stopped() {
		text += fmt.Sprintf("\nExited     code %d%s", v.Exit.Code, exitOutput(v.Exit))
	} else if v.Exit != nil && v.Exit.Deadline {
		text += "\nStopped    at its deadline"
	}
	if v.Result != "" {
		text += "\n\n" + v.Result
	}
	_, err := fmt.Fprintln(q.plain(), text)
	return err
}

func formatTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04 MST") }

// deadlineText is a session's deadline as listed: its time, "none" for a
// live session without one, or "-" once it no longer applies.
func deadlineText(phase string, until time.Time) string {
	switch d := deadline.At(until); {
	case !livePhase(phase):
		return "-"
	case !d.Set():
		return deadline.NoneArg
	default:
		return formatTime(d.Time())
	}
}

// writeCatalogueTable prints the sessions as a table.
func writeCatalogueTable(w io.Writer, c catalogue) error {
	if len(c.Sessions) == 0 {
		_, err := fmt.Fprintln(w, "No sessions.")
		return err
	}
	// A pulled session is listed by both catalogues, so name the catalogue
	// whenever rows come from more than one.
	several := slices.ContainsFunc(c.Sessions, func(r catalogueRow) bool { return r.Executor != c.Sessions[0].Executor })
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	header := []string{"ID", "HARNESS", "LOGIN", "PHASE", "PLACEMENT", "DEADLINE"}
	// Remote control that is on lets someone prompt the agent from elsewhere.
	remote := slices.ContainsFunc(c.Sessions, func(r catalogueRow) bool { return r.RemoteOn || r.RemoteUnknown })
	if remote {
		header = append(header, "REMOTE")
	}
	if several {
		header = append(header, "LISTED BY")
	}
	_, _ = fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range c.Sessions {
		ends := deadlineText(r.Phase, r.Deadline)
		// A harness whose credential the gateway holds has no login.
		row := []string{shortID(r.ID), cmp.Or(string(r.Harness), "-"), cmp.Or(r.Login, "-"), r.Phase,
			cmp.Or(r.Placement, "-"), ends}
		if remote {
			state := "-"
			if r.RemoteOn {
				state = "on"
			} else if r.RemoteUnknown {
				state = "maybe"
			}
			row = append(row, state)
		}
		if several {
			row = append(row, r.Executor)
		}
		_, _ = fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, r := range c.Sessions {
		if r.Problem != "" {
			if _, err := fmt.Fprintln(w, "\n"+damagedText(r.ID, r.Phase, r.Problem, r.Next)+
				remoteUnknownText(shortID(r.ID), r.RemoteUnknown)); err != nil {
				return err
			}
		}
	}
	for _, r := range c.Sessions {
		if r.Phase == phaseStopping && r.Next != "" {
			if _, err := fmt.Fprintln(w, "\n"+stoppingText(r)); err != nil {
				return err
			}
		}
	}
	if c.Truncated {
		_, err := fmt.Fprintln(w, "The list is cut short; narrow it with --context or --project.")
		return err
	}
	return nil
}
