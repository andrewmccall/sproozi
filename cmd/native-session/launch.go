package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/boundedio"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/nativepty"
)

// nativeAdapter holds what differs between supported harnesses inside the
// supervisor. The lifecycle around it (gate, observe, stop) is shared. Every
// function is required for a managed kind, except those named in
// optionalAdapterFields (TestEveryAdapterSetsEveryRequiredFunction), so a
// partly filled adapter fails a test rather than panicking in a sandbox.
type nativeAdapter struct {
	executable string
	// home is the harness's native home.
	home *string
	// prepare installs launch-generated files for a native process resuming
	// thread ("" for a new conversation) and returns its arguments and
	// environment, extending env.
	prepare func(c config, thread string, env []string) ([]string, []string, error)
	// observe reports the selected native thread and the turn a stop may end at.
	observe func(s *server) (string, string, error)
	// turnless reports that a gated first visit has no native conversation
	// to keep: none started, or its only turn ended without completing.
	turnless func(s *server) bool
	// open names the conversation the person had open when the harness ended,
	// whatever its last turn's state, or none when there is nothing to save.
	// known is false when its files don't tell. Only the exit report asks,
	// once the harness ended (ADR 0101).
	open func(s *server) (thread string, known bool)
	// note, optional, reads which sessions the running harness, launched as
	// that process, has open, for an open that can't tell once it is gone.
	note func(launched int) map[string]bool
	// waiting describes, in fixed words, what a graceful stop that has not
	// yet observed an ended turn waits for.
	waiting func(s *server) string
	// completion, optional, reports lifecycle diagnostics when the harness
	// has them.
	completion func(s *server) *harness.NativeCompletion
	// dialog is what only the person can end and a stop begun now would wait
	// for, with their input paused, or empty. Nil for a harness whose dialogs
	// hold no stop.
	dialog func(s *server) string
	// finish ends the process once its turn ended.
	finish func(n *nativepty.Supervisor, ctx context.Context) (nativepty.Exit, error)
	// quits: finish asks the harness to quit rather than killing it.
	quits bool
	// settle maps that exit to the supervisor's exit code and, when the
	// process did not stop as expected, a problem to report.
	settle func(nativepty.Exit) (int, string)
	// namesSession: the supervisor names a new conversation at launch
	// rather than learning the harness's own choice.
	namesSession bool
	// observesHooks: the harness reports its lifecycle through Claude
	// Code's hook command (opClaudeHook, read by claudeHook), which the
	// supervisor refuses for every other kind.
	observesHooks bool
	// companion, optional, starts the second process that a launch's terminal
	// with args needs, and returns nil for a launch that needs none.
	companion func(c config, args, env []string, login *loginSync) (*companion, error)
	// abandoned, optional, ends what still runs in the companion once the
	// terminal ended by itself.
	abandoned func(s *server)
	// remote, when set, switches the harness's remote control on and off; a
	// kind whose registry entry offers it needs one.
	remote *remoteAdapter
}

var nativeAdapters = map[harness.NativeKind]nativeAdapter{
	harness.NativeCodex: {
		executable: codexExecutable,
		home:       &codexHome,
		prepare:    prepareCodexLaunch,
		observe:    (*server).observeCodexTurn,
		turnless:   (*server).codexTurnless,
		open:       (*server).codexOpen,
		waiting:    (*server).codexWaiting,
		companion:  startCodexServer,
		abandoned:  (*server).interruptCodex,
		remote:     codexRemote,
		// Codex quits itself after the ended turn and must exit cleanly.
		finish: (*nativepty.Supervisor).QuitAfterCompletedTurn,
		quits:  true,
		settle: func(exit nativepty.Exit) (int, string) {
			if exit.Code != 0 || exit.Reason != nativepty.NativeExit {
				code := exit.Code
				if code == 0 {
					code = 1
				}
				return code, "native quit did not exit normally"
			}
			return 0, ""
		},
	},
	harness.NativeClaude: {
		executable: claudeExecutable,
		home:       &claudeHome,
		prepare:    prepareClaudeLaunch,
		observe:    (*server).observeClaudeTurn,
		turnless:   (*server).claudeTurnless,
		open:       (*server).claudeOpen,
		waiting:    (*server).claudeWaiting,
		completion: (*server).claudeCompletion,
		dialog:     (*server).claudeDialog,
		// Claude Code's hooks report each prompt, tool and stop.
		observesHooks: true,
		remote:        claudeRemote,
		// The turn was observed to end; the supervisor stops Claude itself.
		finish: (*nativepty.Supervisor).Stop,
		settle: func(exit nativepty.Exit) (int, string) {
			if exit.Reason != nativepty.ForcedStop {
				return 0, "native controlled stop did not finish"
			}
			return 0, ""
		},
	},
	harness.NativeCopilot: {
		executable:   copilotExecutable,
		home:         &copilotHome,
		prepare:      prepareCopilotLaunch,
		observe:      (*server).observeCopilotTurn,
		turnless:     (*server).copilotTurnless,
		open:         (*server).copilotOpenSession,
		note:         copilotMarked,
		waiting:      (*server).copilotWaiting,
		dialog:       (*server).copilotDialog,
		namesSession: true,
		// The journal proved the turn's end; the supervisor stops Copilot itself.
		finish: (*nativepty.Supervisor).Stop,
		settle: func(exit nativepty.Exit) (int, string) {
			if exit.Reason != nativepty.ForcedStop {
				return 0, "native controlled stop did not finish"
			}
			return 0, ""
		},
	},
}

func adapterFor(kind harness.NativeKind) (nativeAdapter, error) {
	adapter, ok := nativeAdapters[kind]
	if !ok {
		return nativeAdapter{}, errors.New("unsupported native harness")
	}
	return adapter, nil
}

func prepareCodexLaunch(c config, thread string, env []string) ([]string, []string, error) {
	if err := installCodexProjectTrust(codexHome); err != nil {
		return nil, nil, err
	}
	profile, err := loadProfile(c)
	if err != nil {
		return nil, nil, fmt.Errorf("profile: %w", err)
	}
	if err := installManagedCodex(codexHome, profile); err != nil {
		return nil, nil, err
	}
	// Every command of Codex reads the requirements, so write them first.
	if err := installCodexRequirements(c, thread); err != nil {
		return nil, nil, err
	}
	env = append(env, "CODEX_HOME="+codexHome)
	args := codexArguments(c, thread)
	if notice := codexMigrationNotice(env); notice != "" {
		args = append([]string{"-c", notice}, args...)
	}
	return args, env, codexRefusedConnection(c, args, env)
}

// codexRequirements is where the image's /etc/codex/requirements.toml points.
// Codex goes without it when it is absent. Tests replace it.
var codexRequirements = "/tmp/sproozi-native/codex-requirements.toml"

// installCodexRequirements has Codex supply the approved instructions itself
// where the launch's own setting doesn't reach: an app that starts a
// conversation through the app server sends instructions of its own, and a
// conversation of an earlier visit, whichever the person opens, keeps those it
// began with. A visit that can have neither has no such file, and one that an
// earlier launch left is removed.
func installCodexRequirements(c config, thread string) error {
	if err := os.Remove(codexRequirements); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove an earlier launch's Codex requirements: %w", err)
	}
	if c.RemoteName == "" && thread == "" {
		return nil
	}
	f, err := os.OpenFile(codexRequirements, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return fmt.Errorf("write Codex's requirements: %w", err)
	}
	_, err = f.Write(harness.CodexRequirements(c.Instructions))
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("write Codex's requirements: %w", err)
	}
	return nil
}

// codexRefusedConnection reports a connection of Sproozi's that the policy of
// the person's ChatGPT workspace switches off, which Codex does without a word.
// Codex itself explains a policy that refuses its sandbox mode or a local
// session, and ends. Nothing is reported when Codex can't say.
func codexRefusedConnection(c config, args, env []string) error {
	if c.ClientConfig == nil || codexSignedInAs() != codexChatGPT {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, codexExecutable, append([]string{"mcp", "list", "--json"}, codexSettings(args)...)...)
	cmd.Env, cmd.Dir = env, workspace
	out := &boundedio.Buffer{Max: 1 << 20}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil || out.Exceeded() {
		return nil
	}
	return refusedConnection(out.Bytes(), append(slices.Clone(c.ClientConfig.MCPServers), api.ControlMCPServer))
}

func refusedConnection(listed []byte, ours []string) error {
	var servers []struct {
		Name    string  `json:"name"`
		Enabled bool    `json:"enabled"`
		Reason  *string `json:"disabled_reason"`
	}
	if json.Unmarshal(listed, &servers) != nil {
		return nil
	}
	for _, server := range servers {
		if !server.Enabled && server.Reason != nil && slices.Contains(ours, server.Name) {
			return fmt.Errorf("the policy of your ChatGPT workspace refuses the MCP server %q, which Sproozi needs; "+
				"ask the workspace's administrator to allow it, or use another account", server.Name)
		}
	}
	return nil
}

// codexMigrationNotice acknowledges every model upgrade in the Codex
// binary's own bundled catalog, as choosing "Use existing model" would, so
// the "Try new model" prompt never holds an unattended session or switches
// the model in force. Codex has no single setting that disables the prompt;
// notice.model_migrations is the record it keeps of acknowledged upgrades.
// A catalog that cannot be read only leaves the prompt possible.
func codexMigrationNotice(env []string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, codexExecutable, "debug", "models", "--bundled")
	cmd.Env, cmd.Dir = env, workspace
	out := &boundedio.Buffer{Max: 8 << 20}
	cmd.Stdout = out
	err := cmd.Run()
	if out.Exceeded() {
		err = fmt.Errorf("catalog %w of 8 MiB", boundedio.ErrExceeded)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "native-session: Codex model catalog unavailable; model upgrade prompts stay enabled:", err)
		return ""
	}
	notice, err := migrationNotice(out.Bytes())
	if err != nil {
		fmt.Fprintln(os.Stderr, "native-session: Codex model catalog unreadable; model upgrade prompts stay enabled:", err)
	}
	return notice
}

// migrationNotice turns a Codex model catalog into one -c override that
// records each model's upgrade as already acknowledged.
func migrationNotice(catalog []byte) (string, error) {
	var parsed struct {
		Models []struct {
			Slug    string `json:"slug"`
			Upgrade *struct {
				Model string `json:"model"`
			} `json:"upgrade"`
		} `json:"models"`
	}
	if err := json.Unmarshal(catalog, &parsed); err != nil {
		return "", err
	}
	var entries []string
	for _, m := range parsed.Models {
		if m.Upgrade == nil || !modelSlug.MatchString(m.Slug) || !modelSlug.MatchString(m.Upgrade.Model) {
			continue
		}
		entries = append(entries, strconv.Quote(m.Slug)+"="+strconv.Quote(m.Upgrade.Model))
	}
	if len(entries) == 0 {
		return "", nil
	}
	return "notice.model_migrations={" + strings.Join(entries, ",") + "}", nil
}

var modelSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// codexNoDaemonFlag runs Codex in one process.
const codexNoDaemonFlag = "--no-daemon"

// codexInlineFlag keeps Codex's output in the terminal's scrollback.
const codexInlineFlag = "--no-alt-screen"

// codexFullAccess leaves Codex the sandbox's limits alone, without asking.
var codexFullAccess = []string{codexConfigFlag, `sandbox_mode="danger-full-access"`,
	codexConfigFlag, `approval_policy="never"`}

func codexArguments(c config, id string) []string {
	encoded, _ := json.Marshal(c.Instructions)
	const permissionFlag, sandboxFlag = "--ask-for-approval", "--sandbox"
	args := []string{codexNoDaemonFlag, codexInlineFlag, sandboxFlag, "danger-full-access",
		permissionFlag, "never", "--cd", workspace}
	if c.RemoteName != "" {
		// Codex refuses the two permission flags with --remote. Without the
		// settings, the terminal asks the app server for its own defaults.
		// Codex refuses them too when it resumes a conversation, which has the
		// app server's.
		args = []string{"--remote", "unix://" + codexSocket(), codexInlineFlag, "--cd", workspace}
		if id == "" {
			args = append(args, codexFullAccess...)
		}
	}
	args = append(args, "-c", "developer_instructions="+string(encoded),
		"-c", "check_for_update_on_startup=false",
		// From 0.176 Codex lists skills to the model by name only. Keep each
		// description, which says when to use sproozi-access or a profile skill.
		"-c", "features.omit_skill_descriptions=false")
	for _, option := range c.Options {
		args = append(args, "-c", option)
	}
	if c.ClientConfig != nil {
		for _, option := range c.ClientConfig.CodexOptions() {
			args = append(args, "-c", option)
		}
	}
	if c.Model != "" && !harness.NativeArgsSelectModel(harness.NativeCodex, c.Args) {
		args = append(args, "--model", c.Model)
	}
	args = append(args, c.Args...)
	if id != "" {
		args = append(args, "resume", id)
	}
	if c.Task != "" {
		args = append(args, "--", c.Task)
	}
	return args
}

func (s *server) observeNativeTurn() (string, string, error) {
	s.mu.Lock()
	kind := s.config.Harness
	s.mu.Unlock()
	adapter, err := adapterFor(kind)
	if err != nil {
		return "", "", err
	}
	return adapter.observe(s)
}

// turnWaiting is the wait text of a harness whose journal shows whether its
// first turn has started, as Codex's and Copilot's do.
func turnWaiting(kind harness.NativeKind, started bool) string {
	name := harness.NativeDisplayName(kind)
	if !started {
		return name + " to start its first turn"
	}
	return "the current " + name + " turn to complete"
}
func (s *server) writeInput(a *nativepty.Attachment, data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.life.phase.takesInput() {
		return 0, errors.New("native terminal input is gated")
	}
	n, err := a.Write(data)
	if n > 0 {
		s.inputGeneration++
		s.lastInputAt = time.Now()
	}
	return n, err
}
