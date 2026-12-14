package harness

import (
	"fmt"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/nativeconfig"
)

// Harness arguments are the user's own command-line arguments for one
// execution's stock harness. The supervisor appends them after the flags it
// sets itself, so a later repeat of a flag it owns could replace its value. The
// flags below are those Sproozi must keep: they select the workspace, sandbox
// and approval mode, provider routing, trusted instructions, the native
// conversation and the lifecycle hooks completion depends on. They are refused;
// every other argument reaches the harness unchanged. The gateway enforces
// network access and credentials whatever the harness is told.
const (
	// NativeArgsMax bounds how many harness arguments one execution carries.
	NativeArgsMax = 64
	// NativeArgMaxBytes bounds one harness argument.
	NativeArgMaxBytes = 4096
	// remoteName is Codex's and Copilot's remote-session flag and OpenCode's
	// remote MCP transport.
	remoteName = "remote"
	// modelName is the model option's long name and Codex's model configuration key.
	modelName = "model"
)

// controlledFlag names one option a harness takes. value reports that it takes
// a value, either as the next argument or after "=" (or, for a short name,
// joined to it).
type controlledFlag struct {
	long  []string
	short string
	value bool
	why   string
}

const (
	whyApproval  = "Sproozi runs the harness unattended with its own sandbox and approval mode"
	whyWorkspace = "Sproozi fixes the managed workspace directory"
	whyProvider  = "Sproozi routes the model provider through its gateway"
	whyThread    = "Sproozi selects the native conversation to start or resume"
	whySetting   = "Sproozi supplies this setting itself"
	whyLifecycle = "Sproozi observes the interactive terminal and its lifecycle hooks to stop the session safely"
)

var codexControlled = []controlledFlag{
	{long: []string{"sandbox"}, short: "s", value: true, why: whyApproval},
	{long: []string{"ask-for-approval"}, short: "a", value: true, why: whyApproval},
	{long: []string{"dangerously-bypass-approvals-and-sandbox", "yolo"}, why: whyApproval},
	{long: []string{"approve-for-me", "not-so-yolo"}, why: whyApproval},
	{long: []string{"full-auto"}, why: whyApproval},
	{long: []string{"cd"}, short: "C", value: true, why: whyWorkspace},
	{long: []string{"worktree"}, why: whyWorkspace},
	{long: []string{"oss"}, why: whyProvider},
	{long: []string{"local-provider"}, value: true, why: whyProvider},
	{long: []string{"profile"}, short: "p", value: true, why: whyProvider},
	{long: []string{remoteName, "remote-auth-token-env"}, value: true, why: whyLifecycle},
	{long: []string{"no-alt-screen", "no-daemon"}, why: whySetting},
}

// ConfigOverride is a harness's command-line option that sets one
// configuration key, such as Codex's -c key=value. Its value is a dotted key,
// whose parts may be TOML-quoted, then "=" and the key's value. The zero value
// is a harness with no such option.
type ConfigOverride struct {
	// Flag is the option in each spelling; its value is the next argument,
	// or follows "=" (or, for a short name, is joined to it).
	Flag controlledFlag
	// ControlledKeys are the keys Sproozi sets, each with every key below
	// it; an override of one is refused (see ValidateNativeArgs).
	ControlledKeys []string
	// ModelKey is the key that chooses the model (see NativeArgsSelectModel).
	ModelKey string
}

// modelFlag is the model option of a harness that spells it only --model.
var modelFlag = controlledFlag{long: []string{modelName}, value: true}

// codexModelFlag is Codex's model option, --model or -m.
var codexModelFlag = controlledFlag{long: []string{modelName}, short: "m", value: true}

// codexConfigOverride is Codex's -c/--config override and the keys Sproozi
// sets, or that change what it sets. mcp_servers is the whole table: a launch
// renders every approved connection there beside the control connection, and
// which names are approved varies by launch
// (TestEveryKeyACodexLaunchSetsIsControlled).
var codexConfigOverride = ConfigOverride{
	Flag: controlledFlag{long: []string{"config"}, short: "c", value: true},
	ControlledKeys: []string{
		"developer_instructions", "instructions", "model_instructions_file", "experimental_instructions_file",
		"model_provider", "model_providers", "mcp_servers", "projects", "sandbox_mode",
		"sandbox_workspace_write", "approval_policy", "approvals_reviewer", "check_for_update_on_startup",
		"profile", "profiles", "notice", "features.omit_skill_descriptions",
	},
	ModelKey: modelName,
}

var claudeControlled = []controlledFlag{
	{long: []string{"permission-mode", "permission-prompts"}, value: true, why: whyApproval},
	{long: []string{"dangerously-skip-permissions", "allow-dangerously-skip-permissions"}, why: whyApproval},
	{long: []string{"tools", "allowedTools", "allowed-tools"}, value: true, why: whySetting},
	{long: []string{"mcp-config", "plugin-dir", "plugin-url", "settings", "setting-sources"}, value: true, why: whySetting},
	{long: []string{"strict-mcp-config", "bare", "safe-mode", "restricted"}, why: whySetting},
	{long: []string{"system-prompt", "system-prompt-file", "append-system-prompt", "append-system-prompt-file"},
		value: true, why: whySetting},
	{long: []string{"resume"}, short: "r", value: true, why: whyThread},
	{long: []string{"continue"}, short: "c", why: whyThread},
	{long: []string{"session-id", "from-pr", "teleport"}, value: true, why: whyThread},
	{long: []string{"fork-session", "no-session-persistence"}, why: whyThread},
	{long: []string{"print"}, short: "p", why: whyLifecycle},
	{long: []string{"output-format", "input-format", "remote-control", "cloud", "environment"}, value: true,
		why: whyLifecycle},
	{long: []string{"bg", "background", "desktop", "tmux"}, why: whyLifecycle},
	{long: []string{"worktree"}, short: "w", value: true, why: whyWorkspace},
}

var copilotControlled = []controlledFlag{
	{long: []string{"allow-all", "yolo", "allow-all-tools", "allow-all-paths", "allow-all-urls"}, why: whyApproval},
	{long: []string{"additional-mcp-config", "disable-mcp-server", "mcp-github-auth", "plugin-dir", "bash-env"},
		value: true, why: whySetting},
	{long: []string{"disable-builtin-mcps", "enable-all-github-mcp-tools", "no-custom-instructions", "no-auto-update",
		"no-bash-env", "trust-folder"}, why: whySetting},
	{long: []string{"add-github-mcp-tool", "add-github-mcp-toolset"}, value: true, why: whySetting},
	{long: []string{"resume"}, short: "r", value: true, why: whyThread},
	{long: []string{"continue"}, why: whyThread},
	{long: []string{"session-id", "connect"}, value: true, why: whyThread},
	{long: []string{"prompt"}, short: "p", value: true, why: whyLifecycle},
	{long: []string{"output-format", "stream", "share"}, value: true, why: whyLifecycle},
	{long: []string{"acp", remoteName, "remote-export", "silent", "share-gist"}, short: "s", why: whyLifecycle},
}

// NativeConfigOverrideKeys lists the key of each configuration override in
// args, in every spelling ValidateNativeArgs reads, as a TOML dotted key
// whose every part is a quoted basic string, so it reads back as the same
// key whatever characters a part holds: "" for an override it cannot read.
// A kind without a ConfigOverride has none.
func NativeConfigOverrideKeys(kind NativeKind, args []string) []string {
	h, err := Managed(kind)
	if err != nil {
		return nil
	}
	var keys []string
	for i := 0; i < len(args); i++ {
		parts, consumed, ok := h.ConfigOverride.keyParts(args, i)
		if !ok {
			continue
		}
		quoted := make([]string, len(parts))
		for n, part := range parts {
			quoted[n] = nativeconfig.QuoteKeyPart(part)
		}
		keys = append(keys, strings.Join(quoted, "."))
		i += consumed
	}
	return keys
}

// NativeArgsBounded checks only the size of harness arguments: how many,
// how long and that none holds a NUL. A stored record checks this when it
// loads; which arguments Sproozi refuses is checked, by ValidateNativeArgs,
// where a launch is created and where one is started, so a record holding
// arguments an earlier release accepted still loads and its session can
// still end (ADR 0073).
func NativeArgsBounded(args []string) error {
	if len(args) > NativeArgsMax {
		return fmt.Errorf("harness arguments: at most %d are accepted", NativeArgsMax)
	}
	for _, arg := range args {
		if len(arg) > NativeArgMaxBytes || strings.ContainsAny(arg, "\x00") {
			return fmt.Errorf("harness arguments: each must be at most %d bytes without NUL", NativeArgMaxBytes)
		}
	}
	return nil
}

// ValidateNativeArgs refuses harness arguments that would replace a flag
// Sproozi controls, with a message naming the flag and why. A refusal is
// explicit; Sproozi never rewrites the user's arguments.
func ValidateNativeArgs(kind NativeKind, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if err := kind.Validate(); err != nil {
		return err
	}
	if err := NativeArgsBounded(args); err != nil {
		return err
	}
	h, _ := Managed(kind)
	controlled := h.RefusedFlags
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			// The supervisor adds the conversation to resume after these
			// arguments; a bare "--" would turn it into positional input.
			return fmt.Errorf("harness argument %q is refused: Sproozi adds the conversation to resume after "+
				"the harness arguments; remove it", arg)
		}
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
			// Each client reads "-ab" as "-a -b" and "-mNAME" as "-m NAME",
			// so a cluster could hold a refused flag. Read on its own, each
			// option is judged by the rules below.
			return fmt.Errorf("harness argument %q is refused: Sproozi judges each short option on its own; "+
				"write each as a separate argument and give a value as the next argument (\"-a -b\", not \"-ab\"; "+
				"\"-m NAME\", not \"-mNAME\")", arg)
		}
		// An option whose value is the next argument needs one that is not
		// itself an option.
		for _, f := range []controlledFlag{h.ConfigOverride.Flag, h.ModelFlag} {
			if !f.bare(arg) {
				continue
			}
			if i+1 >= len(args) {
				return fmt.Errorf("harness argument %q is refused: it needs a value after it, and Sproozi adds the "+
					"conversation to resume after the harness arguments; give its value", arg)
			}
			if strings.HasPrefix(args[i+1], "-") {
				return fmt.Errorf("harness argument %q is refused: its value %q begins with \"-\", so the harness "+
					"could read it as an option; give a value", arg+" "+args[i+1], args[i+1])
			}
		}
		if key, consumed, ok := h.ConfigOverride.key(args, i); ok {
			if key == "" {
				return fmt.Errorf("harness argument %q is refused: a configuration override is a TOML key, "+
					"\"=\" and a value; remove it",
					strings.Join(args[i:i+consumed+1], " "))
			}
			if refused := h.ConfigOverride.controlled(key); refused != "" {
				return fmt.Errorf("harness argument %q is refused: Sproozi sets %q for %s sessions; remove it",
					strings.Join(args[i:i+consumed+1], " "), refused, kind)
			}
			i += consumed
			continue
		}
		for _, f := range controlled {
			if name, ok := f.matches(arg); ok {
				return fmt.Errorf("harness argument %q is refused: %s for %s sessions; remove %s", arg, f.why, kind, name)
			}
		}
	}
	return nil
}

// NativeArgsSelectModel reports that the user's harness arguments choose the
// model, so the configured default model is left out of the launch.
func NativeArgsSelectModel(kind NativeKind, args []string) bool {
	h, err := Managed(kind)
	if err != nil {
		// No launch reaches a kind the registry does not hold; it reports
		// --model, as it always has.
		h.ModelFlag = modelFlag
	}
	for i, arg := range args {
		if _, ok := h.ModelFlag.matches(arg); ok {
			return true
		}
		if key, _, ok := h.ConfigOverride.key(args, i); ok && key == h.ConfigOverride.ModelKey {
			return true
		}
	}
	return false
}

// matches reports whether arg is this option, in any of its spellings, and
// the spelling it used. A long name followed by "=" is the option whether or
// not it takes a value, since a client may read "--flag=value" of one that
// takes none as "--flag".
func (f controlledFlag) matches(arg string) (string, bool) {
	for _, name := range f.long {
		if arg == "--"+name || strings.HasPrefix(arg, "--"+name+"=") {
			return "--" + name, true
		}
	}
	if f.short != "" && !strings.HasPrefix(arg, "--") &&
		(arg == "-"+f.short || f.value && strings.HasPrefix(arg, "-"+f.short)) {
		return "-" + f.short, true
	}
	return "", false
}

// bare reports that arg is a value-taking option spelled without its value,
// which is then the next argument.
func (f controlledFlag) bare(arg string) bool {
	return f.value && (slices.ContainsFunc(f.long, func(name string) bool { return arg == "--"+name }) ||
		f.short != "" && arg == "-"+f.short)
}

// valueAt reads the value of this option at args[i] and how many further
// arguments it consumed. A bare spelling with no argument after it has none.
func (f controlledFlag) valueAt(args []string, i int) (string, int, bool) {
	arg := args[i]
	if f.bare(arg) {
		if i+1 >= len(args) {
			return "", 0, false
		}
		return args[i+1], 1, true
	}
	for _, name := range f.long {
		if value, ok := strings.CutPrefix(arg, "--"+name+"="); ok {
			return value, 0, true
		}
	}
	if f.short != "" && !strings.HasPrefix(arg, "--") {
		if value, ok := strings.CutPrefix(arg, "-"+f.short); ok {
			// "-c=key=value" is "-c key=value", as the client's parser
			// reads a short option's "=".
			return strings.TrimPrefix(value, "="), 0, true
		}
	}
	return "", 0, false
}

// key reads the key of an override at args[i] and how many further
// arguments it consumed.
func (o ConfigOverride) key(args []string, i int) (string, int, bool) {
	parts, consumed, ok := o.keyParts(args, i)
	return strings.Join(parts, "."), consumed, ok
}

// keyParts reads the parts of an override's key at args[i], none for one
// that is not a TOML dotted key followed by "=", and how many further
// arguments it consumed.
func (o ConfigOverride) keyParts(args []string, i int) ([]string, int, bool) {
	value, consumed, ok := o.Flag.valueAt(args, i)
	if !ok {
		return nil, 0, false
	}
	parts, rest, parsed := nativeconfig.DottedKey(value)
	if !parsed || !strings.HasPrefix(rest, "=") {
		// Not a TOML dotted key followed by "=": unparseable, refused.
		return nil, consumed, true
	}
	return parts, consumed, true
}

// controlled is the controlled key that key is, is below, or holds as a
// table that an override of key would replace, or "".
func (o ConfigOverride) controlled(key string) string {
	if i := slices.IndexFunc(o.ControlledKeys, func(c string) bool {
		return key == c || strings.HasPrefix(key, c+".") || strings.HasPrefix(c, key+".")
	}); i >= 0 {
		return o.ControlledKeys[i]
	}
	return ""
}
