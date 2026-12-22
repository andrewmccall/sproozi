package harness

import (
	"strings"
	"testing"
)

// fixtureModel is a model name the tests pass.
const fixtureModel = "gpt-5.5"

// nativeModelFlag is the model option every managed harness takes.
const nativeModelFlag = "--model"

// addDirFlag is a flag every managed harness takes and Sproozi leaves alone.
const addDirFlag = "--add-dir"

func TestNativeArgsRefuseOnlyFlagsSprooziControls(t *testing.T) {
	allowed := map[NativeKind][][]string{
		NativeCodex: {
			{nativeModelFlag, fixtureModel}, {"-m", fixtureModel}, {"--search"}, {addDirFlag, "/tmp/x"},
			{"-c", reasoningEffortHigh}, {"--config=model=gpt-5.5"}, {"--enable", "x"},
		},
		NativeClaude: {
			{nativeModelFlag, "sonnet"}, {"--effort", "high"}, {addDirFlag, "/tmp"}, {"-d"}, {"--verbose"},
			{"--disallowedTools", claudeEdit},
		},
		NativeCopilot: {
			{nativeModelFlag, fixtureModel}, {"--reasoning-effort", "high"}, {addDirFlag, "/tmp"},
			{"--deny-tool", "shell(rm)"}, {"--mode", "plan"}, {"--experimental"}, {"-n", "my session"},
		},
	}
	for kind, cases := range allowed {
		for _, args := range cases {
			if err := ValidateNativeArgs(kind, args); err != nil {
				t.Errorf("%s %q refused: %v", kind, args, err)
			}
		}
	}
	refused := map[NativeKind][][]string{
		NativeCodex: {
			{argSandbox, "read-only"}, {"-s", "read-only"}, {"-sread-only"}, {"--sandbox=read-only"},
			{"-a", "on-request"}, {"--ask-for-approval=never"}, {argYolo}, {"--full-auto"},
			{"-C", "/"}, {argCdRoot}, {"--worktree"}, {"--oss"}, {"--local-provider", "ollama"},
			{"--profile", "x"}, {"--remote", "ws://x"}, {"--no-daemon"},
			{"-c", "developer_instructions=x"}, {"-c", `"model_provider"="openai"`},
			{argConfig, "model_providers.openai.base_url=http://x"}, {"-cprojects.x.trust_level=trusted"},
			{"-c", `mcp_servers."sproozi".url=x`}, {"-c", "approval_policy=on-request"}, {"--", "fix it"},
		},
		NativeClaude: {
			{"--permission-mode", "default"}, {"--dangerously-skip-permissions"}, {"--tools", claudeEdit},
			{"--allowedTools=Edit"}, {"--mcp-config", "x.json"}, {"--settings", "{}"}, {"--bare"},
			{"--system-prompt", "x"}, {"--append-system-prompt=x"}, {"-r", "id"}, {"--continue"}, {"-c"},
			{"--session-id", "x"}, {"-p"}, {"--print"}, {"-w", "tree"}, {"--no-session-persistence"},
		},
		NativeCopilot: {
			{"--allow-all"}, {argYolo}, {"--allow-all-urls"}, {"--additional-mcp-config", "@x"},
			{"--disable-mcp-server=sproozi"}, {"--no-custom-instructions"}, {"--resume", "id"}, {"-r"}, {"--continue"},
			{"--session-id=x"}, {"--connect", "x"}, {"-p", "hi"}, {"--prompt=hi"}, {"--acp"}, {"--remote"},
			{"--bash-env=off"}, {"--no-bash-env"}, {"-s"},
		},
	}
	for kind, cases := range refused {
		for _, args := range cases {
			err := ValidateNativeArgs(kind, args)
			if err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s %q accepted: %v", kind, args, err)
			}
		}
	}
	if ValidateNativeArgs(NativeCodex, make([]string, NativeArgsMax+1)) == nil ||
		ValidateNativeArgs(NativeCodex, []string{strings.Repeat("x", NativeArgMaxBytes+1)}) == nil ||
		ValidateNativeArgs(NativeCodex, []string{"a\x00b"}) == nil {
		t.Fatal("unbounded harness arguments accepted")
	}
}

func TestNativeArgsSelectModel(t *testing.T) {
	for _, tc := range []struct {
		kind NativeKind
		args []string
		want bool
	}{
		{NativeCodex, []string{nativeModelFlag, "x"}, true}, {NativeCodex, []string{"-mx"}, true},
		{NativeCodex, []string{"-c", "model=x"}, true}, {NativeCodex, []string{"-c", "model_reasoning_effort=x"}, false},
		{NativeCodex, []string{"--search"}, false},
		{NativeClaude, []string{"--model=x"}, true}, {NativeClaude, []string{"-m"}, false},
	} {
		if got := NativeArgsSelectModel(tc.kind, tc.args); got != tc.want {
			t.Errorf("%s %q selects model = %v", tc.kind, tc.args, got)
		}
	}
}

// A client reads a single-dash argument of several letters as a cluster of
// short options (Claude Code 2.1.318 reads -cv as -c -v, Copilot CLI 1.0.105
// reads -sv as -s -v), so a cluster that holds a refused flag reaches the
// client as that flag. These reached Claude Code as --continue --print and
// Copilot as --silent --prompt.
func TestClusteredShortFlagsAreRefused(t *testing.T) {
	for _, c := range []struct {
		kind NativeKind
		args []string
	}{
		{NativeClaude, []string{"-p"}}, {NativeClaude, []string{"-cp"}}, {NativeClaude, []string{"-pc"}},
		{NativeClaude, []string{"-cr", "00000000-0000-4000-8000-000000000000"}},
		{NativeCopilot, []string{"-s"}}, {NativeCopilot, []string{"-sp", "do it"}},
		{NativeCopilot, []string{"-sr", "abc"}},
	} {
		refused(t, c.kind, c.args...)
	}
}

// Every refused flag of every managed harness is refused in every spelling
// its client reads: a long name alone, with its value next, or with "=" and a
// value, which Claude Code 2.1.318 accepts for a flag that takes none
// (--continue=x is --continue); a short name alone, with "=" or a value
// joined, and clustered first or last with other short options. A cluster
// is refused whatever it holds, so a value joined to an allowed short option
// is refused too and is written as the next argument instead.
//
// No pinned client expands an abbreviated long option, so --cont is not
// --continue and needs no refusal: Claude Code 2.1.318, Codex 0.166.0 and
// Copilot CLI 1.0.105 each reject --versio and --hel as unknown rather than
// reading them as --version and --help.
func TestEveryRefusedFlagIsRefusedInEverySpelling(t *testing.T) {
	for _, kind := range ManagedKinds() {
		h, err := Managed(kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range h.RefusedFlags {
			for _, name := range f.long {
				refused(t, kind, "--"+name)
				refused(t, kind, "--"+name, "x")
				refused(t, kind, "--"+name+"=x")
			}
			if f.short == "" {
				continue
			}
			for _, args := range [][]string{
				{"-" + f.short}, {"-" + f.short, "x"}, {"-" + f.short + "=x"}, {"-" + f.short + "x"},
				{"-" + f.short + "d"}, {"-d" + f.short}, {"-d" + f.short, "x"}, {"-dv" + f.short + "q"},
			} {
				refused(t, kind, args...)
			}
		}
		for _, args := range [][]string{{"-mx"}, {"-dv"}, {"-m" + fixtureModel}} {
			refused(t, kind, args...)
		}
	}
}

// The documented harness arguments, and short options written one per
// argument, still pass.
func TestDocumentedHarnessArgumentsPass(t *testing.T) {
	documented := [][]string{{nativeModelFlag, fixtureModel}}
	for _, kind := range ManagedKinds() {
		cases := append(documented, []string{"-d", "-v"})
		if kind == NativeCodex {
			cases = append(cases, []string{nativeModelFlag, fixtureModel, "-c", reasoningEffortHigh},
				[]string{"-m", fixtureModel, "-c", reasoningEffortHigh})
		}
		for _, args := range cases {
			if err := ValidateNativeArgs(kind, args); err != nil {
				t.Errorf("%s %q refused: %v", kind, args, err)
			}
		}
	}
}
