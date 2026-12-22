//nolint:goconst // Flag names and value names read best as literals in the command table.
package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// Command names.
const (
	cmdRun          = "run"
	cmdSessions     = "sessions"
	cmdStatus       = "status"
	cmdAttach       = "attach"
	cmdRemote       = "remote"
	cmdStop         = "stop"
	cmdResume       = "resume"
	cmdCancel       = "cancel"
	cmdRemove       = "rm"
	cmdMove         = "move"
	cmdPull         = "pull"
	cmdRecover      = "recover"
	cmdInit         = "init"
	cmdDoctor       = "doctor"
	cmdService      = "service"
	cmdCredentials  = "credentials"
	cmdImages       = "images"
	cmdCertificates = "certificates"
	cmdVersion      = "version"
	cmdHelp         = "help"
)

// Verbs of the setup commands.
const (
	verbStatus    = "status"
	verbStart     = "start"
	verbStop      = "stop"
	verbRun       = "run"
	verbSet       = "set"
	verbList      = "list"
	verbPrepare   = "prepare"
	verbBuild     = "build"
	verbRenew     = "renew"
	verbRotateCA  = "rotate-ca"
	verbReplaceCA = "replace-ca"
)

// group places a command in the top-level help; hidden commands are not listed.
type group int

const (
	hidden group = iota
	groupSessions
	groupRemote
	groupSetup
)

// command declares one subcommand. Its flags are the only ones it accepts, so
// help, parsing and the command reference all come from this table.
type command struct {
	name    string
	aliases []string
	// operands follow the name in the usage line.
	operands string
	summary  string
	// about is the longer description command help prints.
	about string
	group group
	// flags lists visible flags in help order; hiddenFlags are accepted but
	// not shown, for scripts and the administrator's hand-written setup.
	flags, hiddenFlags []string
	// verbs are the accepted first operands; hiddenVerbs are accepted but not
	// shown. A verb in operandVerbs takes one further operand.
	verbs, hiddenVerbs, operandVerbs []string
	// session commands take one session ID; path commands take an optional PATH.
	session, path bool
	// optionalID: a session command that chooses a running session itself
	// when it is given no ID.
	optionalID bool
	// harnessArgs commands pass the arguments after "--" to the agent.
	harnessArgs bool
}

// locationFlags select a hand-written configuration or a control socket
// instead of an installation. They are hidden: --root is the location flag.
var locationFlags = []string{"config", "socket"}

var commands = []command{
	{name: cmdRun, operands: "[PATH] [-- AGENT ARGS]", group: groupSessions, path: true, harnessArgs: true,
		summary: "Start an agent on a Git repository (default: the current directory)",
		about: "Start an agent on a copy of the Git repository at PATH, in an isolated container, and connect\n" +
			"your terminal to it. PATH defaults to the current directory. Arguments after -- go to the\n" +
			"agent program unchanged, for example: sproozi run -- --model gpt-5.\n\n" +
			"With --remote, switch on remote control once the agent runs, show how to open it and leave\n" +
			"the session running; \"sproozi help remote\" explains it.\n\n" +
			deadlineHelp + "\n\n" +
			"With --cluster, start the session in a Kubernetes cluster instead and connect to it. It\n" +
			"belongs to --repository or --project and starts from that approved repository, or from\n" +
			"PATH when given, which this command copies as it does here and uploads. Ctrl-] detaches\n" +
			"and leaves it running; attach, stop, resume, status, cancel and rm with --cluster reach it.\n" +
			"With --task or --task-file, submit a task the cluster runs to completion instead.",
		flags: []string{"harness", "login", "detach", "remote", "allow-clipboard", "include-ignored", "max-duration",
			"cluster", "context", "namespace", "task", "task-file",
			"repository", "project", "json", "root"},
		hiddenFlags: append([]string{"id", "operation", "workspace-from", "checkpoint-digest", "revision"},
			locationFlags...)},
	{name: cmdSessions, aliases: []string{"ls"}, group: groupSessions, summary: "List sessions",
		about: "List the sessions on this machine and in the cluster. Sessions on this machine are listed\n" +
			"only while the Sproozi service runs; this command never starts it.",
		flags: []string{"cluster", "context", "namespace", "project", "json", "root"}, hiddenFlags: locationFlags},
	{name: cmdStatus, operands: "ID", group: groupSessions, session: true, summary: "Show a session",
		flags: []string{"cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(false)},
	{name: cmdAttach, operands: "ID", group: groupSessions, session: true,
		summary: "Connect your terminal to a running session; Ctrl-] detaches",
		flags:   []string{"allow-clipboard", "cluster", "context", "namespace", "root"}, hiddenFlags: sessionPlumbing(false)},
	{name: cmdRemote, operands: "[ID]", group: groupSessions, session: true, optionalID: true,
		summary: "Control a running session from your phone or browser",
		about: "Switch on a running session's remote control, and print the link, or the code that pairs a\n" +
			"phone, and the QR code that open it in its vendor's own app. Run it again to see them. Without\n" +
			"ID it takes the only running session, or asks which. The session and its terminal keep running;\n" +
			"\"sproozi attach\" opens it. Some agents must be started for it, with \"sproozi run --remote\" or\n" +
			"\"sproozi resume ID --remote\"; this command says so.\n\n" +
			"The conversation then also goes to the vendor's remote-control service, and anyone signed in\n" +
			"to the same account can prompt the agent. It needs an agent that signs in to its own\n" +
			"account, and stays on until --off or until the session stops. A resumed or moved session\n" +
			"starts with it off.",
		flags: []string{"off", "cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(false)},
	{name: cmdStop, operands: "ID", group: groupSessions, session: true,
		summary: "Stop a session after the agent's current turn and keep its work",
		flags:   []string{anywayFlag, "cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(true)},
	{name: cmdResume, operands: "ID [-- AGENT ARGS]", group: groupSessions, session: true, harnessArgs: true,
		summary: "Continue a stopped session where it left off",
		about: "Continue a stopped session where it left off and connect your terminal to it (-d skips that).\n" +
			"Arguments after -- go to the agent program unchanged; a session in a cluster takes none.\n\n" +
			deadlineHelp,
		flags: []string{"detach", "remote", "allow-clipboard", "max-duration", "cluster", "context", "namespace",
			"json", "root"},
		hiddenFlags: sessionPlumbing(true)},
	{name: cmdCancel, operands: "ID", group: groupSessions, session: true,
		summary: "Stop a session now and discard it: it cannot be resumed",
		flags:   []string{"cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(true)},
	{name: cmdRemove, operands: "ID", group: groupSessions, session: true,
		summary: "Delete a stopped or cancelled session and its saved work",
		about: "Delete a stopped or cancelled session and its saved work, which cannot be undone.\n" +
			"The session's commits and files may exist nowhere else. In a terminal, rm says so, names\n" +
			"the way to copy them out, and asks first; --yes skips that. With --json, or without a\n" +
			"terminal, it deletes without asking.",
		flags: []string{yesFlag, "cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(false)},
	{name: cmdRecover, operands: "ID", group: groupSessions, session: true,
		summary: "Finish a start, stop, move or cancel that was interrupted",
		flags:   []string{"cluster", "context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(false)},
	{name: cmdMove, operands: "ID --local|--cluster", group: groupRemote, session: true,
		summary: "Move a running session between this machine and a cluster",
		about: "Move a running session after the agent's current turn: --local brings it to this machine,\n" +
			"--cluster sends it to a cluster. It takes the workspace and every chat its agent wrote, and asks\n" +
			"first, as stop does, when the save would leave something out.",
		flags:       []string{anywayFlag, "local", "cluster", "context", "namespace", "json", "root"},
		hiddenFlags: sessionPlumbing(true)},
	{name: cmdPull, operands: "ID", group: groupRemote, session: true,
		summary: "Bring a stopped session from a cluster to this machine",
		about: "Bring a stopped session from a cluster to this machine, with its workspace and every chat its\n" +
			"agent wrote.",
		flags: []string{"context", "namespace", "json", "root"}, hiddenFlags: sessionPlumbing(true)},
	{name: cmdInit, group: groupSetup, summary: "Set up this machine to run agents in Docker",
		about: "Set up Sproozi on this machine: the agent image, a private Docker network, certificates,\n" +
			"your provider key and the background service. In a terminal it asks which agent to set up\n" +
			"and how it signs in, unless --harness and a sign-in option answer that. Run it again to\n" +
			"add another agent, or to repair the installation.",
		flags: []string{"harness", "model", "credential-file", "credential-stdin", "skip-credential-check",
			"token", "chatgpt", "sign-in", "login",
			"provider-url", "provider-ca-file", "instructions-file", "image", "build", "port", "no-service",
			"timeout", "json", "root"}},
	{name: cmdDoctor, group: groupSetup, summary: "Check the installation without changing it",
		flags: []string{"check-provider", "json", "root"}},
	{name: cmdService, operands: "status|start|stop", group: groupSetup,
		summary: "Show, start or stop the background service",
		verbs:   []string{verbStatus, verbStart, verbStop}, hiddenVerbs: []string{verbRun},
		flags: []string{"leave-running", "json", "root"}, hiddenFlags: []string{"config"}},
	{name: cmdCredentials, operands: "set AGENT|PROVIDER | list", group: groupSetup,
		summary: "Set or list provider keys",
		about: "Store or replace the provider key an agent uses, named by the agent or its provider\n" +
			"(" + credentialNameList() + "), or list the stored keys.\n" +
			"Keys stay outside the agent's container and are never printed.",
		verbs: []string{verbSet, verbList}, operandVerbs: []string{verbSet},
		flags: []string{"credential-file", "credential-stdin", "skip-credential-check", "json", "root"}},
	{name: cmdImages, operands: "status|prepare|build", group: groupSetup,
		summary: "Show, prepare or build container images",
		about: "Use prepare after upgrading sproozi to change this machine's agent image to the new\n" +
			"release's. Sessions that still need the earlier image are named, and keep it.\n" +
			"Use build to build native and control images without an installation, from --build DIR,\n" +
			"the release source installed with the CLI, or the matching release source bundle.\n" +
			"Builds load locally; add --push and --image-prefix to publish to your registry.",
		verbs: []string{verbStatus, verbPrepare, verbBuild},
		flags: []string{"image", "build", "image-prefix", "image-tag", "platform", "push", "json", "root"}},
	{name: cmdCertificates, operands: "status|renew|rotate-ca|replace-ca", group: groupSetup,
		summary: "Show or maintain this machine's certificate authority",
		verbs:   []string{verbStatus, verbRenew, verbRotateCA, verbReplaceCA}, flags: []string{"json", "root"}},
	{name: cmdVersion, group: groupSetup, summary: "Show the version", flags: []string{"json"}},
}

// credentialNameList names what "credentials set" accepts: "a, b or c".
func credentialNameList() string {
	names := credentialNames()
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// deadlineHelp says how long a session runs and where that is set.
const deadlineHelp = "A session runs until you stop it, or until its deadline if it has one. --max-duration 8h\n" +
	"sets one for this run or resume, and --max-duration none removes it; the session keeps\n" +
	"that choice when resumed. Otherwise \"maxDuration\" in config.json in the installation\n" +
	"directory sets the default (none when it is absent; restart the service after changing it).\n" +
	"A cluster may cap a --cluster run. \"sproozi stop\" keeps the work; \"sproozi resume\" starts a new deadline."

// sessionPlumbing are the hidden flags of a session command: the full ID,
// the retry operation and the location flags.
func sessionPlumbing(operation bool) []string {
	flags := []string{"id"}
	if operation {
		flags = append(flags, "operation")
	}
	return append(flags, locationFlags...)
}

// flagSpec describes a flag once: its value name, if it takes one, and help.
type flagSpec struct {
	value, help, short string
}

func (f flagSpec) boolean() bool { return f.value == "" }

var flagSpecs = map[string]flagSpec{
	"harness": {value: "NAME",
		help: "agent to run: " + harness.ManagedKindList() + " (default: the first one set up)"},
	"detach":          {short: "d", help: "start without connecting your terminal"},
	"remote":          {help: "switch on remote control, show how to open it and leave the session running"},
	"off":             {help: "switch remote control off; the session keeps running"},
	"allow-clipboard": {help: "let the untrusted agent set your clipboard through the terminal; it can never read it"},
	"include-ignored": {value: "PATH", help: "also copy this Git-ignored file into the session; repeatable"},
	"max-duration": {value: "DURATION",
		help: "how long this session may run, such as 8h, or none for no deadline (default: maxDuration in config.json)"},
	"cluster": {help: "run the session in a Kubernetes cluster instead of on this machine"},
	"context": {value: "NAME", help: "kubeconfig context or file for the cluster (default: sproozi)"},
	"namespace": {value: "NS",
		help: "namespace of the cluster executor, not of Sproozi itself (default: the context's)"},
	"task":                  {value: "TEXT", help: "task for a --cluster run to complete (without one it is interactive)"},
	"task-file":             {value: "FILE", help: "task for a --cluster run, from a UTF-8 file of at most 16 KiB"},
	"repository":            {value: "NAME", help: "approved repository for a --cluster run"},
	"project":               {value: "ID", help: "approved project for a --cluster run"},
	"json":                  {help: "print JSON instead of text"},
	anywayFlag:              {help: "stop or move also when the save would leave something out"},
	yesFlag:                 {help: "delete without asking"},
	"root":                  {value: "PATH", help: "installation directory (default: $SPROOZI_ROOT or ~/.sproozi)"},
	"local":                 {help: "move it to this machine"},
	"model":                 {value: "MODEL", help: "model the agent requests (default: the agent's own default)"},
	"credential-file":       {value: "FILE", help: "read the provider key from a file only you can read"},
	"credential-stdin":      {help: "read the provider key from standard input"},
	"skip-credential-check": {help: "do not ask the provider to check the key"},
	"sign-in":               {help: "let the agent sign in to its own provider account instead of storing a key"},
	"login": {value: "NAME",
		help: "named login of an agent that signs in itself, for several accounts (default: default)"},
	"token": {
		help: "the stored credential is a sign-in token, such as the one claude setup-token prints, not an API key"},
	"chatgpt":           {help: "sign the gateway in to your ChatGPT plan in the browser, for an OpenAI agent"},
	"provider-url":      {value: "URL", help: "address of a private provider endpoint (default: the public one)"},
	"provider-ca-file":  {value: "FILE", help: "PEM CA bundle for a private provider endpoint"},
	"instructions-file": {value: "FILE", help: "approved instructions for every session, at most 16 KiB (first run)"},
	"image":             {value: "REF", help: "agent image as REPOSITORY@sha256:DIGEST or a local sha256: ID"},
	"image-prefix":      {value: "PREFIX", help: "images build: output repository prefix (default: sproozi-local)"},
	"image-tag":         {value: "TAG", help: "images build: output tag (default: CLI version, or dev)"},
	"platform":          {value: "PLATFORMS", help: "images build: linux/amd64 or linux/arm64 (both with --push)"},
	"push":              {help: "images build: publish to --image-prefix instead of loading locally"},
	"build":             {value: "DIR", help: "build from a Sproozi source directory"},
	"port": {value: "PORT",
		help: "first port to try for this agent's gateway (default 18443, or the next free one)"},
	"no-service":     {help: "write the configuration without starting the service"},
	"timeout":        {value: "DURATION", help: "give up after this long (default: 30m)"},
	"check-provider": {help: "also ask each provider to check its key"},
	"leave-running":  {help: "stop the service even while sessions run; they run on until their deadline"},
	// Hidden plumbing for scripts and hand-written administrator setups.
	"id":                {value: "UUID", help: "session ID"},
	"operation":         {value: "UUID", help: "operation ID to repeat a request whose outcome is unknown"},
	"workspace-from":    {value: "UUID", help: "retained session to start a --cluster run from"},
	"checkpoint-digest": {value: "SHA256", help: "checkpoint of that session"},
	"revision":          {value: "COMMIT", help: "commit of that session"},
	"config":            {value: "FILE", help: "hand-written configuration file instead of an installation"},
	"socket":            {value: "PATH", help: "service control socket"},
}

// commandFlagHelp replaces a flag's help where one command uses it differently.
var commandFlagHelp = map[string]map[string]string{
	cmdSessions: {"project": "list only this project's sessions",
		"cluster": "list only the cluster's sessions (the sproozi context unless --context)",
		"context": "list only this cluster's sessions: a kubeconfig context or file"},
	cmdStatus: {"cluster": "show a session in the cluster (the sproozi context unless --context)",
		"context": "show a session in this cluster: a kubeconfig context or file"},
	cmdAttach: {"cluster": "attach to a session in the cluster (the sproozi context unless --context)",
		"context": "attach to a session in this cluster: a kubeconfig context or file"},
	cmdRemote: {"cluster": "control a session in the cluster (the sproozi context unless --context)",
		"context": "control a session in this cluster: a kubeconfig context or file"},
	cmdStop: {"cluster": "stop a session in the cluster (the sproozi context unless --context)",
		"context": "stop a session in this cluster: a kubeconfig context or file"},
	cmdResume: {"cluster": "resume a session in the cluster (the sproozi context unless --context)",
		"context": "resume a session in this cluster: a kubeconfig context or file"},
	cmdCancel: {"cluster": "cancel a session in the cluster (the sproozi context unless --context)",
		"context": "cancel a session in this cluster: a kubeconfig context or file"},
	cmdRemove: {"cluster": "delete a session in the cluster (the sproozi context unless --context)",
		"context": "delete a session in this cluster: a kubeconfig context or file"},
	cmdRecover: {"cluster": "recover a session in the cluster (the sproozi context unless --context)",
		"context": "recover a session in this cluster: a kubeconfig context or file"},
	cmdPull: {"context": "cluster to pull from, the first time: a kubeconfig context or file"},
	cmdMove: {"cluster": "move it to a cluster"},
}

// flagHelp is a flag's help for this command.
func (c command) flagHelp(name string) string {
	if text, ok := commandFlagHelp[c.name][name]; ok {
		return text
	}
	return flagSpecs[name].help
}

func findCommand(name string) (command, bool) {
	for _, c := range commands {
		if c.name == name || slices.Contains(c.aliases, name) {
			return c, true
		}
	}
	return command{}, false
}

func (c command) usageLine() string {
	line := "sproozi " + c.name
	if c.operands != "" {
		line += " " + c.operands
	}
	if len(c.flags) > 0 {
		line += " [flags]"
	}
	return line
}

// flagLabel is how help spells a flag, with its short form and value name.
func flagLabel(name string) string {
	spec := flagSpecs[name]
	label := "    --" + name
	if spec.short != "" {
		label = "-" + spec.short + ", --" + name
	}
	if !spec.boolean() {
		label += " " + spec.value
	}
	return label
}

// printUsage writes a command's help: usage, description and one line per flag.
func (c command) printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage: %s\n\n", c.usageLine())
	about := c.about
	if about == "" {
		about = c.summary + "."
	}
	_, _ = fmt.Fprintln(w, about)
	if len(c.aliases) > 0 {
		_, _ = fmt.Fprintf(w, "\nAlso: sproozi %s\n", strings.Join(c.aliases, ", sproozi "))
	}
	if len(c.flags) == 0 {
		return
	}
	width := 0
	for _, name := range c.flags {
		width = max(width, len(flagLabel(name)))
	}
	_, _ = fmt.Fprintln(w, "\nFlags:")
	for _, name := range c.flags {
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, flagLabel(name), c.flagHelp(name))
	}
}

// printTopUsage writes the grouped command list.
func printTopUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Sproozi runs coding agents in isolated containers. Your provider keys stay outside\n"+
		"the container, and every request the agent makes is checked.\n\n"+
		"Usage: sproozi COMMAND [ARGS] [flags]")
	width := 0
	for _, c := range commands {
		if c.group != hidden {
			width = max(width, len(commandLabel(c)))
		}
	}
	for _, g := range []struct {
		group group
		title string
	}{{groupSessions, "Sessions"}, {groupRemote, "Cluster"}, {groupSetup, "Setup"}} {
		_, _ = fmt.Fprintf(w, "\n%s:\n", g.title)
		for _, c := range commands {
			if c.group == g.group {
				_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, commandLabel(c), c.summary)
			}
		}
	}
	_, _ = fmt.Fprintln(w, "\nStart with \"sproozi init\", then \"sproozi run\" in a Git repository.\n"+
		"Run \"sproozi help COMMAND\" for a command's flags.")
}

func commandLabel(c command) string {
	return strings.Join(append([]string{c.name}, c.aliases...), ", ")
}

func helpRequested(arg string) bool {
	return slices.Contains([]string{"-h", "-help", "--help"}, arg)
}

// suggest returns the candidate closest to name when it is close enough to
// be a likely misspelling, otherwise "".
func suggest(name string, candidates []string) string {
	for _, candidate := range candidates {
		if len(name) >= 3 && strings.HasPrefix(candidate, name) {
			return candidate
		}
	}
	best, bestDistance := "", -1
	for _, candidate := range candidates {
		if d := distance(name, candidate); bestDistance < 0 || d < bestDistance {
			best, bestDistance = candidate, d
		}
	}
	allowed := 1
	if len(name) > 4 {
		allowed = 2
	}
	if bestDistance < 0 || bestDistance > allowed {
		return ""
	}
	return best
}

// distance is the optimal string alignment distance: insertions, deletions,
// substitutions and swaps of adjacent letters each count once.
func distance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// commandNames lists every name and alias a user may type.
func commandNames() []string {
	names := []string{cmdHelp}
	for _, c := range commands {
		names = append(names, c.name)
		names = append(names, c.aliases...)
	}
	return names
}
