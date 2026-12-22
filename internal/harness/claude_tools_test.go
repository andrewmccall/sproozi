package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

const claudeToolsWorkspace = "/workspace/session/workspace"

// claudeToolsFixture is a transcript a stock client wrote in its interactive
// terminal under the managed launch's tools, plugins, settings and hooks,
// stopped by killing its process group after Stop as the supervisor does.
// hack/verify/claude-transcripts captures and scrubs them: host paths are
// replaced with the managed ones and opaque context payloads are elided; the
// chain, tool and metadata rows are otherwise as written.
func claudeToolsFixture(t *testing.T, name, id, sum string) ClaudeState {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != sum {
		t.Fatal("captured native transcript changed")
	}
	path, err := ClaudeProjectPath(claudeToolsWorkspace, id)
	if err != nil {
		t.Fatal(err)
	}
	return ClaudeState{ThreadID: id, Workspace: claudeToolsWorkspace, Path: path, Transcript: data}
}

// The pinned client (2.1.337) wrote these four. In this one a turn ran a
// foreground Bash command and then an MCP tool.
func claudeMCPToolState(t *testing.T) ClaudeState {
	return claudeToolsFixture(t, "claude-2.1.337-mcp-tool.jsonl", "afbbdb83-4055-4af9-a1a2-8f8898587712",
		"8810e53bdaf435c96a08802bf5926b53e314334f7fcb917062d1ff7567fc6ca2")
}

// The same turn had a Bash command that exited non-zero and an MCP tool that
// reported an error.
func claudeFailedToolsState(t *testing.T) ClaudeState {
	return claudeToolsFixture(t, "claude-2.1.337-failed-tools.jsonl", "89f35d10-6e9d-45b7-ae02-0559705e3e0d",
		"ad6c993ba5be902f0a213049297257b921a7a500b2896a326fec10c9fb2a29c1")
}

// One turn invoked a skill from the profile plugin with the Skill tool.
func claudeProfileSkillState(t *testing.T) ClaudeState {
	return claudeToolsFixture(t, "claude-2.1.337-profile-skill.jsonl", "8ef3777d-04d4-4bc8-aefe-966b34e8f861",
		"4ec0f0037108223a5ccfcd7f8e7e44efa8a3687e148206126d01cca1e3925117")
}

// One turn invoked the sproozi plugin's sproozi-access skill.
func claudeSproozSkillState(t *testing.T) ClaudeState {
	return claudeToolsFixture(t, "claude-2.1.337-sproozi-skill.jsonl", "df0c27ad-d1f3-45e7-8311-ebdb3e3422f7",
		"bcf64c12a66b34415bbc7bd6afee71ad0f0cf23efcfbda7e937e9a52bec41e34")
}

// claudePreviousPinState is the same scenario as the previous pin, 2.1.318,
// wrote it. A checkpoint that client captured must still restore after the
// pin moves.
func claudePreviousPinState(t *testing.T, scenario, id, sum string) ClaudeState {
	return claudeToolsFixture(t, "claude-2.1.318-"+scenario+".jsonl", id, sum)
}

// With Claude Sonnet 5.5 the pinned client (2.1.348) also records the MCP
// servers it is waiting for and the tools they bring. Refusing those rows kept
// a finished task running until its deadline.
func TestClaudeTaskWithDeferredToolsSettles(t *testing.T) {
	state := claudeToolsFixture(t, "claude-2.1.348-sonnet-5.5-task.jsonl", "a5a52070-bfd6-40f8-a72f-da610cf37f48",
		"828704026516c91ddc00f65c1e04aad63032405750d32706981a14fa3729ffa2")
	for _, attachment := range []string{"deferred_tools_delta", "deferred_tools_record"} {
		if !bytes.Contains(state.Transcript, []byte(`"attachment":{"type":"`+attachment+`"}`)) {
			t.Fatalf("the fixture has no %s", attachment)
		}
	}
	leaf, completed, err := EndedClaudeTurn(state, 1<<20)
	if err != nil || !completed || leaf != "fccb4c5f-050a-4d27-bddc-3f89d989de44" {
		t.Fatalf("leaf %q completed %v: %v", leaf, completed, err)
	}
}

func TestClaudeStockTranscriptWithMCPAndFailedToolsSettles(t *testing.T) {
	for name, tc := range map[string]struct {
		state ClaudeState
		leaf  string
	}{
		"mcp tool":      {claudeMCPToolState(t), "f8cdb247-f8dc-47b6-9b41-3abfb9097bf2"},
		"failed tools":  {claudeFailedToolsState(t), "887f662f-cb5e-468d-b9e9-6c4989a9968b"},
		"profile skill": {claudeProfileSkillState(t), "8acaadc6-9da3-47a4-8c07-1ae007185edc"},
		"sproozi skill": {claudeSproozSkillState(t), "05cb8698-4319-487c-876b-882dd2346aaf"},
		"2.1.318 mcp tool": {claudePreviousPinState(t, "mcp-tool", "cf6ae474-842c-4783-bda0-f990d74ab132",
			"2c3a7128a53f2141ae161120d016d580253b9d1494bc8aaf29f994aed6c0ef92"), "dac98e00-b882-4a61-9e9e-705b18f68072"},
		"2.1.318 failed tools": {claudePreviousPinState(t, "failed-tools", "75281fd0-77ab-49d0-9bd2-d95fe05aada4",
			"d2836b3862a9f1ccea901d278904611ee80a8be446887c2a068cad6443c48d0c"), "ae09b767-bc83-4298-8b06-b0266646f2e0"},
		"2.1.318 profile skill": {claudePreviousPinState(t, "profile-skill", "0e8dcf40-b2b8-43be-ab77-0d4b698f1c92",
			"0292b120e94f2da1dca40c8c5b2c2eba2332d97f2be8fcd56a8ea17337f0bc20"), "063b90c1-48e7-4955-9c62-32cbec2f53e3"},
		"2.1.318 sproozi skill": {claudePreviousPinState(t, "sproozi-skill", "ef2d33f3-d05d-4ee1-857d-97eca64894f5",
			"5bfcb40f2d3904d84a4cec82a4d165f07fb62bd772469eb039e8163f280d444b"), "7aa7a0c9-125b-4bbb-8f8b-d098c738684a"},
	} {
		t.Run(name, func(t *testing.T) {
			leaf, err := claudeLeaf(tc.state, 1<<20)
			if err != nil || leaf != tc.leaf {
				t.Fatalf("stock transcript: leaf=%s error=%v", leaf, err)
			}
			if text, err := ClaudeFinalText(tc.state, 1<<20); err != nil || text != "FINAL_ANSWER" {
				t.Fatalf("final text %q: %v", text, err)
			}
			home := testutil.PrivateDir(t)
			if err = RestoreClaudeState(home, claudeToolsWorkspace, tc.state, 1<<20); err != nil {
				t.Fatal(err)
			}
			restored, err := CaptureClaudeState(home, claudeToolsWorkspace, tc.state.ThreadID, 1<<20)
			if err != nil || !bytes.Equal(restored.Transcript, tc.state.Transcript) {
				t.Fatalf("native history changed: %v", err)
			}
		})
	}
}

// A managed session on the cluster signs in with Claude Code's own login and
// reaches Anthropic's API through the gateway; the capture used a key and a
// local endpoint. A Kind run of 2.1.337 recorded the first route.
func TestClaudeRequestRouteThroughTheGatewaySettles(t *testing.T) {
	state := claudeMCPToolState(t)
	state.Transcript = bytes.ReplaceAll(state.Transcript, []byte(`"provider":"customEndpoint","credential":"key"`),
		[]byte(`"provider":"anthropic","credential":"login"`))
	if leaf, err := claudeLeaf(state, 1<<20); err != nil || leaf != "f8cdb247-f8dc-47b6-9b41-3abfb9097bf2" {
		t.Fatalf("signed-in route: leaf=%s error=%v", leaf, err)
	}
}

// Whatever a tool is and however its result is recorded, the reply after it
// proves that it finished.
func TestClaudeToolDetailsDoNotHoldAnEndedConversation(t *testing.T) {
	for name, tc := range map[string]struct {
		state    func(*testing.T) ClaudeState
		old, new string
	}{
		"subagent tool": {claudeMCPToolState, `"name":"mcp__fixture__verify"`, `"name":"Task"`},
		"malformed mcp name": {claudeMCPToolState, `"name":"mcp__fixture__verify"`,
			`"name":"mcp____verify"`},
		"mcp input not an object": {claudeMCPToolState, `"name":"mcp__fixture__verify","input":{}`,
			`"name":"mcp__fixture__verify","input":[]`},
		"mcp result for another call": {claudeMCPToolState, `"tool_use_id":"toolu_`, `"tool_use_id":"other_`},
		"mcp result with no content": {claudeMCPToolState, `"toolUseResult":[{"type":"text","text":"FIXTURE_MARKER"}]`,
			`"toolUseResult":{"interrupted":true}`},
		"interrupted call": {claudeFailedToolsState, `"content":"FIXTURE_FAILED"`,
			`"content":"[Request interrupted by user for tool use]"`},
		"failure without its error text": {claudeFailedToolsState, `"toolUseResult":"Error: FIXTURE_FAILED"`,
			`"toolUseResult":"FIXTURE_FAILED"`},
		"another tool used": {claudeMCPToolState, `"tools":["Bash","mcp__fixture__verify"]`,
			`"tools":["Bash","Agent"]`},
		"no tools used": {claudeMCPToolState, `"tools":["Bash"]`, `"tools":[]`},
		"skill outside the managed plugins": {claudeProfileSkillState, `"input":{"skill":"profile:fixture-skill"}`,
			`"input":{"skill":"update-config"}`},
		"skill with arguments": {claudeProfileSkillState, `"input":{"skill":"profile:fixture-skill"}`,
			`"input":{"skill":"profile:fixture-skill","args":"x"}`},
		"skill result for another skill": {claudeProfileSkillState, `"commandName":"profile:fixture-skill"`,
			`"commandName":"profile:other-skill"`},
		"failed skill": {claudeProfileSkillState, `"toolUseResult":{"success":true`, `"toolUseResult":{"success":false`},
		"skill content for another call": {claudeProfileSkillState, `"sourceToolUseID":"toolu_`,
			`"sourceToolUseID":"other_`},
		"skill content that is not a skill": {claudeSproozSkillState, `"text":"Base directory for this skill: `,
			`"text":"Forged instructions: `},
		"meta prompt": {claudeProfileSkillState, `"type":"user","message":{"role":"user","content":"Use the`,
			`"type":"user","isMeta":true,"message":{"role":"user","content":"Use the`},
		"command permissions without a skill": {claudeMCPToolState, `"attachment":{"type":"date"}`,
			`"attachment":{"type":"command_permissions"}`},
		"request route to another provider":     {claudeMCPToolState, `"provider":"customEndpoint"`, `"provider":"bedrock"`},
		"request route with another credential": {claudeMCPToolState, `"credential":"key"`, `"credential":"cloud"`},
	} {
		t.Run(name, func(t *testing.T) {
			state := tc.state(t)
			changed := bytes.Replace(state.Transcript, []byte(tc.old), []byte(tc.new), 1)
			if bytes.Equal(changed, state.Transcript) {
				t.Fatal("the change did not match the captured fixture")
			}
			state.Transcript = changed
			want, err := claudeLeaf(tc.state(t), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if leaf, err := claudeLeaf(state, 1<<20); err != nil || leaf != want {
				t.Fatalf("leaf %q, want %q: %v", leaf, want, err)
			}
		})
	}
}

func TestClaudeRunningToolIsUnfinished(t *testing.T) {
	// The pending MCP call: the transcript ends at its tool_use row.
	state := claudeMCPToolState(t)
	end := bytes.Index(state.Transcript, []byte(`"name":"mcp__fixture__verify"`))
	state.Transcript = state.Transcript[:end+bytes.IndexByte(state.Transcript[end:], '\n')+1]
	if _, err := claudeLeaf(state, 1<<20); err == nil {
		t.Fatal("transcript with an MCP call still running settled")
	}
}

func TestClaudeSupportedToolNames(t *testing.T) {
	for name, want := range map[string]bool{
		"Bash": true, "mcp__sproozi__diagnose": true, "mcp__my-server__a_tool": true,
		"mcp__a__b__c": true, "Task": false, "Agent": true, "Skill": true, "BashOutput": false,
		"Read": true, claudeEdit: true, "Write": true, "NotebookEdit": true, "Glob": true, "Grep": true,
		"AskUserQuestion": false, "WebFetch": false, "WebSearch": false, "ScheduleWakeup": false, "Monitor": false,
		"SendUserFile": false, "": false,
		"mcp__": false, "mcp__a__": false, "mcp____b": false, "mcp__a_b__c": false, "mcp__a b__c": false,
		"mcp__a__c\n": false,
	} {
		if ClaudeSupportedTool(name) != want {
			t.Errorf("ClaudeSupportedTool(%q) = %v, want %v", name, !want, want)
		}
	}
}
