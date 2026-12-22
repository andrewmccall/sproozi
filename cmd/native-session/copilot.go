package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// copilotEntry is Copilot's registry entry: its credential variables, sign-in
// file and MCP file name.
var copilotEntry, _ = harness.Managed(harness.NativeCopilot)

// copilotMCP and copilotBashEnv are launch-generated, outside the workspace
// and portable state.
var copilotMCP = "/tmp/sproozi-native/" + copilotEntry.MCP.File

const copilotBashEnv = "/tmp/sproozi-native/copilot-bash-env"

// copilotCredential reports how a Copilot launch reaches its provider, from
// the variables NativeBaseEnvironment set in env: the gateway-held key, a
// gateway-held GitHub token, or neither, its own sign-in.
func copilotCredential(env []string) harness.NativeCredential {
	set := func(name string) bool {
		return slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, name+"=") })
	}
	switch {
	case set(copilotEntry.KeyEnv):
		return harness.CredentialKey
	case set(copilotEntry.TokenEnv):
		return harness.CredentialToken
	}
	return harness.CredentialSignIn
}

// prepareCopilotLaunch writes Copilot's launch files and returns its
// arguments (ADR 0048). thread is the session to start or resume: the
// supervisor names a new one itself, so it never adopts a session Copilot
// chose. Copilot keeps its login in its registry SignInFile, config.json, so
// trust is merged into that file rather than replacing it.
func prepareCopilotLaunch(c config, thread string, env []string) ([]string, []string, error) {
	if thread == "" {
		return nil, nil, errors.New("copilot launch needs a session ID")
	}
	if err := os.MkdirAll(copilotHome, 0700); err != nil {
		return nil, nil, err
	}
	if err := trustCopilotWorkspace(filepath.Join(copilotHome, copilotEntry.SignInFile)); err != nil {
		return nil, nil, err
	}
	if err := linkCopilotApp(); err != nil {
		return nil, nil, err
	}
	profile, err := loadProfile(c)
	if err != nil {
		return nil, nil, fmt.Errorf("profile: %w", err)
	}
	mcp, err := c.ClientConfig.CopilotMCPConfig()
	if err != nil {
		return nil, nil, err
	}
	// Without a keychain Copilot asks before storing its own sign-in in
	// config.json; the login store is that file, so it may.
	settings, _ := json.Marshal(map[string]any{"storeTokenPlaintext": true})
	instructions := c.Instructions + "\n\n" + profileInstructions(profile, harness.NativeCopilot)
	if err = os.RemoveAll(filepath.Join(copilotHome, "skills")); err != nil {
		return nil, nil, err
	}
	if err = errors.Join(
		installManagedFile(filepath.Join(copilotHome, "settings.json"), settings, 0600),
		installManagedFile(filepath.Join(copilotHome, harness.NativeUserInstructionsFile(harness.NativeCopilot)),
			[]byte(instructions), 0400),
		installManagedSkill(copilotHome),
		installProfileSkills(copilotHome, profile),
		installManagedFile(copilotMCP, []byte(mcp), 0400)); err != nil {
		return nil, nil, err
	}
	env = append(env, "COPILOT_HOME="+copilotHome, "COPILOT_AUTO_UPDATE=false")
	args := []string{"--session-id", thread, "--allow-all", "--disable-builtin-mcps",
		"--additional-mcp-config", "@" + copilotMCP, "--no-auto-update"}
	model := c.Model
	switch copilotCredential(env) {
	case harness.CredentialKey:
		// A gateway-held key: bring-your-own-key mode on the OpenAI route,
		// offline from GitHub.
		env = append(env, "COPILOT_PROVIDER_BASE_URL=https://api.openai.com/v1", "COPILOT_PROVIDER_TYPE=openai",
			"COPILOT_PROVIDER_WIRE_API=responses", "COPILOT_OFFLINE=true")
		// Bring-your-own-key mode has no default model of its own.
		model = cmp.Or(model, copilotKeyModel)
	case harness.CredentialSignIn:
		// Its own sign-in: Copilot prefers GH_TOKEN, or gh's own token, to
		// its /login, so only the agent's shell gets the gh placeholder.
		if err = installManagedFile(copilotBashEnv, []byte("export GH_TOKEN="+nativeGHPlaceholder+"\n"), 0400); err != nil {
			return nil, nil, err
		}
		env = append(env, "BASH_ENV="+copilotBashEnv)
		args = append(args, "--bash-env=on")
	}
	if model != "" && !harness.NativeArgsSelectModel(harness.NativeCopilot, c.Args) {
		args = append(args, "--model", model)
	}
	return append(args, c.Args...), env, nil
}

// copilotApp is the app the image unpacked (hack/clients/install.sh). The
// agent's home is a small noexec tmpfs where Copilot can't unpack it itself.
const copilotApp = "/opt/sproozi-clients/copilot-cache/copilot/pkg"

// linkCopilotApp points Copilot's cache at the image's unpacked app. An image
// without it leaves Copilot to unpack its own, as on a writable home.
func linkCopilotApp() error {
	if _, err := os.Stat(copilotApp); err != nil {
		return nil
	}
	cache := filepath.Join(agentHome, ".cache", "copilot")
	if err := os.MkdirAll(cache, 0700); err != nil {
		return err
	}
	link := filepath.Join(cache, "pkg")
	if target, err := os.Readlink(link); err == nil && target == copilotApp {
		return nil
	}
	if err := os.RemoveAll(link); err != nil {
		return err
	}
	return os.Symlink(copilotApp, link)
}

// copilotKeyModel is the OpenAI model Copilot uses with a gateway-held key
// when none is configured, from the pinned Codex's model catalog; sproozi init
// --model or a harness --model chooses another.
const copilotKeyModel = "gpt-6.1-sol"

// nativeGHPlaceholder is the gh token the gateway replaces on GitHub routes.
const nativeGHPlaceholder = "sproozi-worker-placeholder"

// trustCopilotWorkspace adds the workspace to config.json's trustedFolders,
// keeping every other field, such as a restored sign-in. Copilot writes the
// file with a comment header, which is dropped.
func trustCopilotWorkspace(path string) error {
	document := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case len(data) > maxSignInBytes:
		return errors.New("copilot config.json exceeds its limit")
	default:
		body := withoutCommentLines(data)
		if len(bytes.TrimSpace(body)) != 0 {
			if err = json.Unmarshal(body, &document); err != nil {
				return fmt.Errorf("copilot config.json: %w", err)
			}
		}
	}
	var trusted []any
	if list, ok := document["trustedFolders"].([]any); ok {
		trusted = list
	}
	if slices.Contains(trusted, any(workspace)) && data != nil {
		return nil
	}
	document["trustedFolders"] = append(trusted, workspace)
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, append(encoded, '\n'))
}

// writePrivate replaces path with data, mode 0600, through a temporary file
// in its directory.
func writePrivate(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".sproozi-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if err = temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(data)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// procDir is the process file system; tests replace it.
var procDir = "/proc"

// copilotSession is the session a stop keeps: the one the person has open. A
// command such as /clear, /new or /fork opens another, which Copilot marks in
// use by its process; a copilot the agent runs with a tool marks its own with
// another process (copilotOwns). /new and /fork leave both open, and what ran
// in the older one goes on, so the session with the person's latest prompt
// decides, not the one written last. A session with no prompt of its own, or
// only refused ones, has nothing to keep: the one used before it is kept. Until
// a journal exists it is the session the visit resumed, or the one the
// supervisor named.
func (s *server) copilotSession() string {
	kept, _ := s.copilotSessions()
	return kept
}

// copilotSessions is copilotSession, and the other sessions that Copilot's
// process has open: what ran in one when the person left it goes on.
func (s *server) copilotSessions() (kept string, others []string) {
	s.mu.Lock()
	named, native, maxBytes := cmp.Or(s.config.ThreadID, s.launchID), s.native, s.config.RolloutMaxBytes
	wasOpen := s.copilotOpen
	s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(copilotHome, "session-state"))
	if err != nil || native == nil {
		return named, nil
	}
	exited := false
	select {
	case <-native.Done():
		// Its marks are gone, and it wrote to every session it had open.
		exited = true
	default:
	}
	type session struct {
		id             string
		open, prompted bool
		at, written    time.Time
	}
	var sessions []session
	open := map[string]bool{}
	for _, entry := range entries {
		written, err := copilotJournalWritten(entry.Name())
		if err != nil {
			continue
		}
		one := session{id: entry.Name(), open: wasOpen[entry.Name()], written: written}
		if !exited {
			one.open = copilotOwns(one.id, native.PID())
		}
		if one.open {
			open[one.id] = true
		}
		state, err := harness.ReadCopilotState(copilotHome, one.id, maxBytes)
		if err == nil {
			one.at, one.prompted = harness.CopilotPrompted(state, maxBytes)
		} else if errors.Is(err, harness.ErrStateTooLarge) {
			one.at, one.prompted = written, true
		}
		sessions = append(sessions, one)
	}
	if !exited {
		s.mu.Lock()
		s.copilotOpen = open
		s.mu.Unlock()
	}
	if len(sessions) == 0 {
		return named, nil
	}
	first := func(a, b bool) int {
		switch {
		case a == b:
			return 0
		case a:
			return 1
		}
		return -1
	}
	kept = slices.MaxFunc(sessions, func(a, b session) int {
		order := cmp.Or(first(a.open && a.prompted, b.open && b.prompted), first(a.prompted, b.prompted))
		// Of sessions let go before the stop, one may be a copilot's that the
		// agent ran in the last turn: it has the later prompt, but was written
		// before that turn ended.
		if a.open && b.open || exited {
			order = cmp.Or(order, a.at.Compare(b.at))
		}
		return cmp.Or(order, a.written.Compare(b.written), first(a.id == named, b.id == named))
	}).id
	for _, other := range sessions {
		if other.open && other.id != kept {
			others = append(others, other.id)
		}
	}
	return kept, others
}

// copilotOwns reports a session marked in use by the supervised Copilot: by the
// process launched, or by its child, as the installed copilot is a launcher
// that runs the client. A copilot that the agent runs descends from the client
// and a shell.
func copilotOwns(session string, launched int) bool {
	locks, _ := filepath.Glob(filepath.Join(copilotHome, "session-state", session, "inuse.*.lock"))
	return slices.ContainsFunc(locks, func(lock string) bool {
		pid, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(lock), "inuse."), ".lock"))
		return err == nil && (pid == launched || parentOf(pid) == launched)
	})
}

// copilotMarked are the sessions that Copilot, launched as that process, has
// marked in use. It reads names only.
func copilotMarked(launched int) map[string]bool {
	open := map[string]bool{}
	entries, _ := os.ReadDir(filepath.Join(copilotHome, "session-state"))
	for _, entry := range entries {
		if copilotOwns(entry.Name(), launched) {
			open[entry.Name()] = true
		}
	}
	return open
}

// parentOf is the process that started pid, or 0 when that is not known.
func parentOf(pid int) int {
	data, _ := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "status"))
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, "PPid:"); ok {
			parent, _ := strconv.Atoi(strings.TrimSpace(value))
			return parent
		}
	}
	return 0
}

// errCopilotElsewhere reports a session the person left in which something
// still runs.
var errCopilotElsewhere = errors.New("another open Copilot session has not ended its turn")

// copilotStuck reports a journal that can't be read whole, and in which nothing
// runs as far as it shows. A last row that stays cut short may have been the end of
// a turn.
func copilotStuck(id string, err error, maxBytes int64) (written time.Time, stuck bool) {
	written, statErr := copilotJournalWritten(id)
	return written, statErr == nil && cannotBeSaved(err) &&
		((errors.Is(err, harness.ErrRowCut) || errors.Is(err, fs.ErrPermission)) && still(written) ||
			harness.CopilotTailIdle(copilotHome, id, maxBytes))
}

// copilotInterrupted is the turn that an earlier visit left without its end.
func copilotInterrupted(state harness.CopilotState, launched launch, maxBytes int64) string {
	path, err := harness.CopilotEventsPath(state.ThreadID)
	if err != nil {
		return ""
	}
	return launched.interrupted(path, state.Events, func(rows []byte) string {
		return harness.CopilotState{ThreadID: state.ThreadID, Events: rows}.Unended(maxBytes)
	})
}

// copilotIdle reports errCopilotElsewhere unless nothing runs in any of ids.
func copilotIdle(ids []string, launched launch, maxBytes int64) error {
	for _, id := range ids {
		state, err := harness.ReadCopilotState(copilotHome, id, maxBytes)
		idle := false
		if err == nil {
			idle, err = harness.CopilotIdle(state, maxBytes)
			idle = idle || copilotInterrupted(state, launched, maxBytes) != ""
		}
		if _, stuck := copilotStuck(id, err, maxBytes); !idle && !stuck {
			path, _ := harness.CopilotEventsPath(id)
			return elsewhere{errCopilotElsewhere, path}
		}
	}
	return nil
}

// errCopilotUnsettled reports a journal that shows no running turn but may be
// about to: a turn ended less than inputSettle ago.
var errCopilotUnsettled = errors.New("copilot journal has not settled after its final turn")

// observeCopilotTurn reports the session's last turn from its journal once
// that turn ended. Terminal input must have settled first, so a prompt
// submitted just before a stop has reached the journal; an exited process has
// none. For a gated stop the journal must have settled too, as a prompt queued
// during a turn starts just after it. A task needs its turn to complete. While
// Copilot runs, nothing may run in any other session it has open.
func (s *server) observeCopilotTurn() (string, string, error) {
	id, others := s.copilotSessions()
	s.mu.Lock()
	if s.life.phase.over() {
		others = nil
	}
	settled := s.inputGeneration == 0 || s.inputSettled() || s.life.phase.over()
	gated := s.life.phase == phaseGated
	task, maxBytes, launched := s.config.Task, s.config.RolloutMaxBytes, s.launched
	s.mu.Unlock()
	if id == "" || !settled {
		return "", "", harness.ErrCopilotTurnIncomplete
	}
	var turn string
	var completed bool
	state, err := harness.ReadCopilotState(copilotHome, id, maxBytes)
	if err == nil {
		state.InterruptedTurn = copilotInterrupted(state, launched, maxBytes)
		turn, completed, err = harness.EndedCopilotTurn(state, maxBytes)
	}
	if written, stuck := copilotStuck(id, err, maxBytes); stuck {
		if othersErr := copilotIdle(others, launched, maxBytes); othersErr != nil {
			return "", "", othersErr
		}
		if s.endsUnsaved(err, written) {
			return id, "", nil
		}
	}
	if err != nil {
		return "", "", err
	}
	if task != "" && !completed {
		return "", "", harness.ErrCopilotTurnIncomplete
	}
	if err = copilotIdle(others, launched, maxBytes); err != nil {
		return "", "", err
	}
	// Read after the rows, so a later row is never missed as quiet.
	written, err := copilotJournalWritten(id)
	if err != nil {
		return "", "", err
	}
	if gated && time.Since(written).Abs() < inputSettle {
		return "", "", errCopilotUnsettled
	}
	return id, turn, nil
}

// copilotJournalWritten is when the session's journal was last written.
func copilotJournalWritten(id string) (time.Time, error) {
	relative, err := harness.CopilotEventsPath(id)
	if err != nil {
		return time.Time{}, err
	}
	info, err := os.Lstat(filepath.Join(copilotHome, filepath.FromSlash(relative)))
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// copilotWaiting is what a graceful stop of Copilot waits for: its first turn
// until the session's journal exists, then the current one.
func (s *server) copilotWaiting() string {
	_, _, err := s.observeCopilotTurn()
	if errors.Is(err, errCopilotUnsettled) {
		return "Copilot's session journal to settle"
	}
	if errors.Is(err, errCopilotElsewhere) {
		return "the Copilot session left running to finish its turn or command" + s.nameOf(copilotHome, err)
	}
	return turnWaiting(harness.NativeCopilot, !errors.Is(err, os.ErrNotExist))
}

// copilotOpenSession is the open session, or none when no session has a journal.
// Copilot keeps more than sessions in their directory, such as its
// .session-operation-locks.
func (s *server) copilotOpenSession() (thread string, known bool) {
	id := s.copilotSession()
	if _, err := copilotJournalWritten(id); err == nil {
		return id, true
	}
	entries, err := os.ReadDir(filepath.Join(copilotHome, "session-state"))
	if err != nil {
		return "", errors.Is(err, os.ErrNotExist)
	}
	for _, entry := range entries {
		if _, err = harness.CopilotEventsPath(entry.Name()); err != nil {
			continue
		}
		if _, err = copilotJournalWritten(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
	}
	return "", true
}

// copilotDialog is the question of the agent's a stop would wait for. Copilot's
// own menus hold no stop.
func (s *server) copilotDialog() string {
	id := s.copilotSession()
	s.mu.Lock()
	maxBytes := s.config.RolloutMaxBytes
	s.mu.Unlock()
	state, err := harness.ReadCopilotState(copilotHome, id, maxBytes)
	if err != nil || !harness.CopilotAsks(state, maxBytes) {
		return ""
	}
	return "the question Copilot asked to be answered"
}

// copilotTurnless reports a first visit with no Copilot conversation to keep.
func (s *server) copilotTurnless() bool {
	id, others := s.copilotSessions()
	s.mu.Lock()
	maxBytes, launched := s.config.RolloutMaxBytes, s.launched
	s.mu.Unlock()
	if copilotIdle(others, launched, maxBytes) != nil {
		return false
	}
	state, err := harness.ReadCopilotState(copilotHome, id, maxBytes)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return err == nil && harness.CopilotTurnless(state, maxBytes)
}
