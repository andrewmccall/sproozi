package harness

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/nativeconfig"
	"sigs.k8s.io/yaml"
)

// These guards fail on a half-added harness and name the next file to change.
// docs/contributing/add-a-harness.md lists every step.

const (
	typesFile    = "../../api/v1alpha1/agentruntime_types.go"
	crdFile      = "../../config/crd/bases/sproozi.com_agentruntimes.yaml"
	registryFile = "internal/harness/registry.go"
)

func markerSelectors(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(typesFile)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`\+kubebuilder:validation:Enum=([^\n]+)\n\s*Harness string`).FindSubmatch(data)
	if m == nil {
		t.Fatalf("no +kubebuilder:validation:Enum marker on RuntimeClientConfig.Harness in %s", typesFile)
	}
	return strings.Split(strings.TrimSpace(string(m[1])), ";")
}

func crdSelectors(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(crdFile)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^(\s+)harness:\n(?:\s+description:[\s\S]*?)?\s+enum:\n((?:\s+- [a-z0-9-]+\n)+)`).FindSubmatch(data)
	if m == nil {
		t.Fatalf("no clientConfig.harness enum in %s; run make manifests", crdFile)
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(m[2])), "\n") {
		out = append(out, strings.TrimPrefix(strings.TrimSpace(line), "- "))
	}
	return out
}

func TestRegistryMatchesTheCRDEnum(t *testing.T) {
	marker, crd, registered := markerSelectors(t), crdSelectors(t), Selectors()
	for _, s := range registered {
		if !slices.Contains(marker, s) {
			t.Errorf("harness %q is registered in %s but missing from the +kubebuilder:validation:Enum marker on "+
				"RuntimeClientConfig.Harness in api/v1alpha1/agentruntime_types.go; add it there, then run make manifests",
				s, registryFile)
		}
	}
	for _, s := range marker {
		if !slices.Contains(registered, s) {
			t.Errorf("harness %q is admitted by the CRD enum in api/v1alpha1/agentruntime_types.go but not registered; "+
				"add a Harness entry for it to the registry in %s", s, registryFile)
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(marker)), slices.Sorted(slices.Values(crd))) {
		t.Errorf("config/crd/bases/sproozi.com_agentruntimes.yaml lists %v but the marker lists %v; run make manifests",
			crd, marker)
	}
}

// Every harness receives the run's MCP servers and the sproozi control
// connection (ADR 0025, ADR 0039); an unregistered selector is refused.
func TestEveryHarnessRendersTheControlConnection(t *testing.T) {
	const gateway = "https://sproozi-gateway.test"
	for _, h := range registry {
		files, err := ContractFiles(h.Selector, []string{"mcp.github"}, gateway, "instructions", "{}")
		if err != nil {
			t.Errorf("harness %q contract: %v; fix its entry in %s", h.Selector, err, registryFile)
			continue
		}
		config, ok := files[h.MCP.File]
		if h.MCP.File == "" || !ok {
			t.Errorf("harness %q has no MCP configuration file; set MCP.File in %s", h.Selector, registryFile)
			continue
		}
		for _, want := range []string{gateway + "/mcp/sproozi", gateway + "/mcp/github"} {
			if !strings.Contains(config, want) {
				t.Errorf("harness %q's %s lacks %s; give its MCPFormat in %s an Entry that renders every connection",
					h.Selector, h.MCP.File, want, registryFile)
			}
		}
		for key := range ManagedContract() {
			if _, ok := files[key]; !ok {
				t.Errorf("harness %q's contract lacks the Sproozi integration file %s", h.Selector, key)
			}
		}
	}
	if _, err := MCPConfig("not-registered", nil, gateway); err == nil {
		t.Fatal("an unregistered harness rendered MCP configuration")
	}
}

// The managed tier is a subset of the registry, and each managed kind has the
// wiring outside this package that has no registry of its own.
func TestManagedKindsAreWired(t *testing.T) {
	directories := map[string]bool{}
	for _, h := range registry {
		if h.Native == "" {
			if nativeconfig.ValidateHarness(h.Selector, "", nil) == nil {
				t.Errorf("internal/nativeconfig accepts native session options for %q, which has no Native kind in %s",
					h.Selector, registryFile)
			}
			continue
		}
		if string(h.Native) != h.Selector {
			t.Errorf("managed harness %q must use its selector as its Native kind in %s", h.Selector, registryFile)
		}
		if h.NativeDirectory == "" || directories[h.NativeDirectory] {
			t.Errorf("managed harness %q needs its own NativeDirectory in %s", h.Selector, registryFile)
		}
		directories[h.NativeDirectory] = true
		if h.Protocol != ProtocolOpenAI && h.Protocol != ProtocolAnthropic {
			t.Errorf("managed harness %q needs a model Protocol in %s, and the gateway handler for it", h.Selector, registryFile)
		}
		if err := h.Native.Validate(); err != nil {
			t.Errorf("managed harness %q: %v", h.Selector, err)
		}
		if err := nativeconfig.ValidateHarness(h.Selector, "", nil); err != nil {
			t.Errorf("managed harness %q is not accepted by nativeconfig.ValidateHarness; add it in "+
				"internal/nativeconfig/claude.go: %v", h.Selector, err)
		}
	}
	if NativeKind("not-registered").Validate() == nil {
		t.Fatal("an unregistered managed kind validated")
	}
}

// Each harness declares what loads its MCP file. A bridge must be one of its
// shipped launch files, with a runtime the test hook can run.
func TestEveryHarnessDeclaresItsMCPLoader(t *testing.T) {
	for _, h := range registry {
		l := h.Loader
		switch {
		case l.Native == (l.Bridge != ""):
			t.Errorf("harness %q must set exactly one of Loader.Native (its client reads %s) or Loader.Bridge "+
				"(a launch file that does) in %s", h.Selector, h.MCP.File, registryFile)
		case l.Bridge != "" && h.LaunchFiles[l.Bridge] == "":
			t.Errorf("harness %q declares MCP bridge %s, which is not one of its LaunchFiles; put it in "+
				"internal/harness/launchfiles and add it with launchFilesNamed in %s", h.Selector, l.Bridge, registryFile)
		case l.Bridge != "" && len(l.Runtime) == 0:
			t.Errorf("harness %q's MCP bridge %s needs a Loader.Runtime, such as node, in %s", h.Selector, l.Bridge,
				registryFile)
		}
		for name, content := range h.LaunchFiles {
			if strings.TrimSpace(content) == "" {
				t.Errorf("harness %q launch file %s is empty", h.Selector, name)
			}
			if shipped, err := fs.ReadFile(launchFiles, "launchfiles/"+name); err != nil || string(shipped) != content {
				t.Errorf("harness %q launch file %s is not internal/harness/launchfiles/%s; put it there and add it "+
					"with launchFilesNamed in %s, so .dockerignore ships it in the image build context",
					h.Selector, name, name, registryFile)
			}
		}
	}
}

// exampleElsewhere exempts a harness whose stock runtime example lives outside
// examples/harnesses, naming the file that shows it.
var exampleElsewhere = map[string]string{"codex": "examples/mcp/agentruntime.yaml"}

// Every harness has a stock runtime example and a row in the reference's
// selector table, which claims to match this registry.
func TestEveryHarnessHasAnExampleAndAReferenceRow(t *testing.T) {
	reference, err := os.ReadFile("../../docs/reference/harnesses.md")
	if err != nil {
		t.Fatal(err)
	}
	section := string(reference)
	if start := strings.Index(section, "## Harness selectors"); start >= 0 {
		section = section[start:]
		if end := strings.Index(section[3:], "\n## "); end >= 0 {
			section = section[:end+3]
		}
	}
	rows := map[string]string{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9-]+)` \\| (yes|no) \\|").FindAllStringSubmatch(section, -1) {
		rows[m[1]] = m[2]
	}
	for _, h := range registry {
		example := "examples/harnesses/agentruntime-" + h.Selector + ".yaml"
		if other, ok := exampleElsewhere[h.Selector]; ok {
			example = other
		}
		if problem := exampleProblem(h, example); problem != "" {
			t.Errorf("harness %q: %s", h.Selector, problem)
		}
		managed := "no"
		if h.Native != "" {
			managed = "yes"
		}
		if got, ok := rows[h.Selector]; !ok || got != managed {
			t.Errorf("harness %q needs a row \"| `%s` | %s |\" in the Harness selectors table of "+
				"docs/reference/harnesses.md", h.Selector, h.Selector, managed)
		}
		delete(rows, h.Selector)
	}
	for selector := range rows {
		t.Errorf("docs/reference/harnesses.md lists %q, which is not registered in %s", selector, registryFile)
	}
}

// exampleProblem checks that a stock runtime example is a valid AgentRuntime
// selecting the harness whose containers read its MCP file, bridge or a launch
// file from the run contract.
func exampleProblem(h Harness, example string) string {
	data, err := os.ReadFile("../../" + example)
	if err != nil {
		return fmt.Sprintf("has no stock runtime example: add %s, starting from "+
			"examples/harnesses/agentruntime-opencode.yaml", example)
	}
	var rt api.AgentRuntime
	if err = yaml.UnmarshalStrict(data, &rt); err != nil || rt.Kind != "AgentRuntime" {
		return fmt.Sprintf("%s is not a valid AgentRuntime (%v); start from "+
			"examples/harnesses/agentruntime-opencode.yaml", example, err)
	}
	if rt.Spec.ClientConfig.Harness != h.Selector {
		return fmt.Sprintf("%s must set spec.clientConfig.harness: %s", example, h.Selector)
	}
	if rt.Spec.ClientConfig.TrustBundleConfigMap.Name == "" {
		return fmt.Sprintf("%s must set spec.clientConfig.trustBundleConfigMap, so the client trusts the gateway", example)
	}
	spec, err := json.Marshal(rt.Spec)
	if err != nil {
		return err.Error()
	}
	if !strings.Contains(string(spec), "HTTPS_PROXY") {
		return fmt.Sprintf("%s's containers never set HTTPS_PROXY; build it from the gateway token as "+
			"examples/harnesses/agentruntime-opencode.yaml does", example)
	}
	if h.RunKeyEnv == "" && !strings.Contains(string(spec), runKeyPlaceholder) &&
		!slices.ContainsFunc(slices.Collect(maps.Values(h.LaunchFiles)), func(file string) bool {
			return strings.Contains(file, runKeyPlaceholder)
		}) {
		return fmt.Sprintf("the Pod gives no key placeholder without RunKeyEnv, but neither %s nor a launch file "+
			"sets %s; set the client's key to it, or set RunKeyEnv when the client reads it from the Pod",
			example, runKeyPlaceholder)
	}
	read := []string{h.MCP.File}
	if h.Loader.Bridge != "" {
		read = append(read, h.Loader.Bridge)
	}
	for name := range h.LaunchFiles {
		read = append(read, name)
	}
	for _, name := range read {
		if strings.Contains(string(spec), "/etc/sproozi/contract/"+name) {
			return ""
		}
	}
	return fmt.Sprintf("%s's containers never read /etc/sproozi/contract/ for any of %v; its command must load "+
		"the MCP file or the launch file that does", example, read)
}

// runKeyPlaceholder is the public key placeholder an AgentRun's client sends,
// as internal/runtime/kubernetes/contract.go names it; that package imports
// this one, so the guard can't reach its constant.
const runKeyPlaceholder = "sproozi-local-placeholder"

// A harness whose client doesn't read its key from the Pod (no RunKeyEnv)
// must supply its own placeholder, or it fails only on a cluster.
func TestExampleProblemRequiresAKeyPlaceholderWithoutRunKeyEnv(t *testing.T) {
	// examples/mcp sets no key: Codex reads the Pod's OPENAI_API_KEY.
	fake := Harness{Selector: string(NativeCodex), MCP: MCPFormat{File: "codex-mcp.toml"}}
	const example = "examples/mcp/agentruntime.yaml"
	if problem := exampleProblem(fake, example); !strings.Contains(problem, runKeyPlaceholder) {
		t.Fatalf("a harness with neither RunKeyEnv nor its own placeholder passed: %q", problem)
	}
	fake.RunKeyEnv = "OPENAI_API_KEY"
	if problem := exampleProblem(fake, example); problem != "" {
		t.Fatalf("a harness that reads the Pod's key failed: %s", problem)
	}
	fake.RunKeyEnv = ""
	fake.LaunchFiles = map[string]string{"fake-launch.py": `env["KEY"] = "` + runKeyPlaceholder + `"`}
	if problem := exampleProblem(fake, example); problem != "" {
		t.Fatalf("a launch file's placeholder was not counted: %s", problem)
	}
}

// The image build context must ship every launch file.
func TestDockerignoreShipsLaunchFiles(t *testing.T) {
	data, err := os.ReadFile("../../.dockerignore")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^!internal/harness/launchfiles/?$`).Match(data) {
		t.Fatal(".dockerignore must re-include internal/harness/launchfiles/, or the manager image build " +
			"fails for every embedded launch file")
	}
}

// reservedEnvExempt names the managed harnesses that declare no ReservedEnv
// and why.
var reservedEnvExempt = map[NativeKind]string{
	NativeCopilot: "its supervisor sets COPILOT_HOME and COPILOT_AUTO_UPDATE, but they have never been refused in a " +
		"launch's explicit environment; kept as it was",
}

// managedFactProblems names each managed fact an entry is missing or gets
// wrong: a managed harness supplies every one, so a new one never silently
// takes another's value, and an AgentRun-only harness supplies none.
func managedFactProblems(h Harness) []string {
	if h.Native == "" && (h.ModelFlag.declared() || h.ConfigOverride.Flag.declared()) {
		return []string{"has no Native kind, so it must not set ModelFlag or ConfigOverride"}
	}
	if h.Native == "" {
		if h.DisplayName != "" || h.Product != "" || h.Executable != "" || h.InstructionsFile != "" || h.KeyEnv != "" ||
			h.RefusedFlags != nil || h.ReservedEnv != nil || h.RemoteExecutor || h.TakesTask || h.Default ||
			h.TokenEnv != "" || h.KeyOptions != nil || h.SignInOptions != nil || h.SignInChoices != nil {
			return []string{"has no Native kind, so it must not set the managed facts"}
		}
		if h.CaptureState != nil {
			return []string{"has no Native kind, so it must not set CaptureState"}
		}
		return nil
	}
	var problems []string
	for _, fact := range []struct {
		name    string
		missing bool
		// or is what a harness without the fact supplies instead.
		or string
	}{
		{"DisplayName", h.DisplayName == "", ""},
		{"Product", h.Product == "", ""},
		{"Executable", !strings.HasPrefix(h.Executable, "/"), ""},
		{"CaptureState", h.CaptureState == nil, ""},
		{"Chats", len(h.Chats.Roots) == 0 || len(h.Chats.Files) == 0 || h.Chats.Prompt == nil, ""},
		{"InstructionsFile", h.InstructionsFile == "", ""},
		{"KeyEnv", h.KeyEnv == "", ""},
		{"ModelFlag", !h.ModelFlag.declared() || !h.ModelFlag.value, ""},
		{"ConfigOverride", !h.ConfigOverride.Flag.declared() && configOverrideExempt[h.Native] == "",
			"or, for a client with no option that sets one configuration key, an entry with that reason in " +
				"configOverrideExempt in internal/harness/facts_test.go"},
		{"RefusedFlags", len(h.RefusedFlags) == 0, ""},
		{"ReservedEnv", len(h.ReservedEnv) == 0 && reservedEnvExempt[h.Native] == "",
			"or an entry with its reason in reservedEnvExempt in internal/harness/registry_test.go"},
		{"SignInChoices", len(h.SignInChoices) == 0, ""},
	} {
		if fact.missing {
			name := fact.name
			if fact.or != "" {
				name += ", " + fact.or + ","
			}
			problems = append(problems, "needs "+name+"; a managed harness must supply every fact, "+
				"see docs/contributing/add-a-harness.md")
		}
	}
	if (h.TokenEnv == "") != (h.TokenPlaceholder == "") {
		problems = append(problems, "must set TokenEnv and TokenPlaceholder together")
	}
	if o := h.ConfigOverride; o.Flag.declared() != (len(o.ControlledKeys) != 0) || o.Flag.declared() != (o.ModelKey != "") {
		problems = append(problems, "must set ConfigOverride's Flag, ControlledKeys and ModelKey together")
	}
	return append(problems, signInChoiceProblems(h)...)
}

// registryProblems runs managedFactProblems over entries and requires
// exactly one managed harness to be the default.
func registryProblems(entries []Harness) []string {
	var problems []string
	defaults := 0
	for _, h := range entries {
		for _, problem := range managedFactProblems(h) {
			problems = append(problems, fmt.Sprintf("harness %q %s", h.Selector, problem))
		}
		if h.Native != "" && h.Default {
			defaults++
		}
	}
	if defaults != 1 {
		problems = append(problems, fmt.Sprintf("exactly one managed harness must be the Default; found %d", defaults))
	}
	return problems
}

// Every registered entry supplies every managed fact, and exactly one managed
// harness is the default.
func TestManagedKindsSupplyEveryFact(t *testing.T) {
	for _, problem := range registryProblems(registry) {
		t.Errorf("%s in %s", problem, registryFile)
	}
	if Default() == "" {
		t.Errorf("Default() names no managed harness in %s", registryFile)
	}
}

// File names that a Python launch file repeats must not drift from the
// registry, which those files cannot read.
func TestLaunchFilesAgreeWithTheirRegistryEntry(t *testing.T) {
	mcpLiteral := regexp.MustCompile(`"([a-z0-9-]+-mcp\.json)"`)
	signIn := regexp.MustCompile(`SIGN_IN_FILE = "([^"]+)"`)
	for _, h := range registry {
		for name, content := range h.LaunchFiles {
			for _, m := range mcpLiteral.FindAllStringSubmatch(content, -1) {
				if m[1] != h.MCP.File {
					t.Errorf("launch file %s names %s, but harness %q's MCP.File in %s is %s", name, m[1], h.Selector,
						registryFile, h.MCP.File)
				}
			}
			for _, m := range signIn.FindAllStringSubmatch(content, -1) {
				if m[1] != h.SignInFile {
					t.Errorf("launch file %s keeps its sign-in in %s, but harness %q's SignInFile in %s is %q", name, m[1],
						h.Selector, registryFile, h.SignInFile)
				}
			}
		}
	}
}

// signInChoiceProblems checks each setup wizard answer: worded, one of the
// wizard's answers, given once, a ChatGPT plan only for an OpenAI harness and
// the harness's own sign-in only when it has a sign-in file.
func signInChoiceProblems(h Harness) []string {
	var problems []string
	labels, answers := map[string]bool{}, map[SignInAnswer]bool{}
	for i, c := range h.SignInChoices {
		switch {
		case strings.TrimSpace(c.Label) == "":
			problems = append(problems, fmt.Sprintf("SignInChoices[%d] needs a Label", i))
		case !slices.Contains([]SignInAnswer{AnswerKey, AnswerChatGPT, AnswerToken, AnswerSignIn}, c.Answer):
			problems = append(problems, fmt.Sprintf("SignInChoices[%d] needs an Answer", i))
		case labels[c.Label] || answers[c.Answer]:
			problems = append(problems, fmt.Sprintf("SignInChoices[%d] repeats an earlier choice", i))
		case c.Answer == AnswerChatGPT && h.Protocol != ProtocolOpenAI:
			problems = append(problems, fmt.Sprintf("SignInChoices[%d] offers a ChatGPT plan, which only an "+
				"OpenAI harness can use", i))
		case c.Answer == AnswerSignIn && h.SignInFile == "":
			problems = append(problems, fmt.Sprintf("SignInChoices[%d] lets the harness sign in itself, which "+
				"needs its SignInFile", i))
		}
		labels[c.Label], answers[c.Answer] = true, true
	}
	stores := map[string]bool{"": true, h.SignInFile: true}
	for i, item := range h.SignInItems {
		if stores[item.Store] || strings.Contains(item.Store, "/") {
			problems = append(problems, fmt.Sprintf("SignInItems[%d] needs a Store name of its own", i))
		}
		if mirrored := item.File != ""; mirrored != (item.Member != "") || mirrored != (item.Clean != nil) {
			problems = append(problems, fmt.Sprintf("SignInItems[%d] needs File, Member and Clean together", i))
		}
		stores[item.Store] = true
	}
	return problems
}

// The configured-MCP reference states two facts. Sessions of every managed
// kind get the servers locally and when they run on a cluster executor,
// including a session moved there; an executor starts tasks and interactive
// sessions itself only for the RemoteExecutor harnesses.
func TestConfiguredMCPReferenceMatchesTheRegistry(t *testing.T) {
	data, err := os.ReadFile("../../docs/reference/configured-mcp.md")
	if err != nil {
		t.Fatal(err)
	}
	var managed, starts []string
	for _, h := range registry {
		if h.Native == "" {
			continue
		}
		managed = append(managed, h.DisplayName)
		if h.RemoteExecutor {
			starts = append(starts, h.DisplayName)
		}
	}
	and := func(names []string) string {
		if len(names) < 2 {
			return strings.Join(names, "")
		}
		return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	}
	lines := strings.Split(string(data), "\n")
	for _, row := range []struct{ where, want string }{
		{"Local sessions (`sproozi run`)", and(managed)},
		{"Sessions on a cluster executor", and(managed)},
	} {
		prefix := "| " + row.where + " | "
		var got []string
		for _, l := range lines {
			if after, ok := strings.CutPrefix(l, prefix); ok {
				cell, _, _ := strings.Cut(after, " |")
				got = append(got, cell)
			}
		}
		if len(got) != 1 || got[0] != row.want {
			t.Errorf("docs/reference/configured-mcp.md needs one %q row naming %q, the managed harnesses in %s; "+
				"it has %q", row.where, row.want, registryFile, got)
		}
	}
	const starter = "it starts tasks and interactive sessions itself only for "
	text := strings.Join(strings.Fields(string(data)), " ")
	_, rest, found := strings.Cut(text, starter)
	got, _, _ := strings.Cut(rest, ".")
	got, _, _ = strings.Cut(got, " (")
	if !found || got != and(starts) {
		t.Errorf("docs/reference/configured-mcp.md must say %q followed by %q, the RemoteExecutor harnesses in %s; "+
			"it says %q", starter, and(starts), registryFile, got)
	}
}
