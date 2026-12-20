package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Codex reads its requirements at every launch, so each launch leaves the file
// it needs and no other.
func TestCodexRequirementsFollowTheLaunch(t *testing.T) {
	for name, tc := range map[string]struct {
		thread, remote string
		want           bool
	}{
		"a new conversation":               {"", "", false},
		"a new one for remote control":     {"", codexRemoteName, true},
		"a resumed one":                    {selected, "", true},
		"a resumed one for remote control": {selected, codexRemoteName, true},
	} {
		t.Run(name, func(t *testing.T) {
			path := codexRequirements
			t.Cleanup(func() { codexRequirements = path })
			codexRequirements = filepath.Join(testutil.PrivateDir(t), "requirements.toml")
			if err := os.WriteFile(codexRequirements, []byte("stale"), 0400); err != nil {
				t.Fatal(err)
			}
			c := config{Harness: harness.NativeCodex, Instructions: instructions, InstructionDigest: digest(),
				RemoteName: tc.remote, RolloutMaxBytes: 1 << 20}
			if err := installCodexRequirements(c, tc.thread); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(codexRequirements)
			if !tc.want {
				if !os.IsNotExist(err) {
					t.Fatalf("kept %q, %v", data, err)
				}
				return
			}
			info, statErr := os.Stat(codexRequirements)
			if err != nil || statErr != nil || info.Mode().Perm() != 0400 ||
				!bytes.Equal(data, harness.CodexRequirements(instructions)) {
				t.Fatalf("wrote %q %v, %v %v", data, info, err, statErr)
			}
		})
	}
}

// The whole launch writes the file, and each image that carries the supervisor
// links Codex's fixed path to it.
func TestCodexLaunchSuppliesTheInstructions(t *testing.T) {
	home, path := codexHome, codexRequirements
	t.Cleanup(func() { codexHome, codexRequirements = home, path })
	codexHome = testutil.PrivateDir(t)
	codexRequirements = filepath.Join(testutil.PrivateDir(t), "requirements.toml")
	c := config{Harness: harness.NativeCodex, Instructions: instructions, InstructionDigest: digest(),
		RemoteName: codexRemoteName, RolloutMaxBytes: 1 << 20}
	if _, _, err := prepareCodexLaunch(c, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(codexRequirements)
	if err != nil || !bytes.Equal(data, harness.CodexRequirements(instructions)) {
		t.Fatalf("the launch wrote %q, %v", data, err)
	}

	link := "ln -s " + path + " /etc/codex/requirements.toml"
	for _, name := range []string{"internal/runtime/docker/image/Dockerfile",
		"hack/verify/orchestration-kind/native.Dockerfile"} {
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), link+"\n") {
			t.Errorf("%s has no %q", name, link)
		}
	}
}

// waitsForCodexRow is what a stop says while a conversation's file has a row
// without its end.
const waitsForCodexRow = "Codex, whose conversation files have an incomplete line"

// A stop that can't go on says why, also where nothing but a cancel ends it.
func TestCodexStopSaysTheTrueReason(t *testing.T) {
	const call = `{"type":"response_item","payload":{"type":"function_call","call_id":"one"}}` + "\n"
	whole := journal("")
	last := strings.LastIndexByte(strings.TrimSuffix(whole, "\n"), '\n') + 1
	for name, tc := range map[string]struct{ rows, other, want string }{
		"a call without its result":      {whole[:last] + call + whole[last:], "", "a Codex tool call to record its result"},
		"a last row cut short":           {whole + `{"type":"event_msg","payl`, "", waitsForCodexRow},
		"a last row without its newline": {strings.TrimSuffix(whole, "\n"), "", waitsForCodexRow},
		"another chat's first row cut":   {whole, `{"type":"session_me`, waitsForCodexRow},
	} {
		t.Run(name, func(t *testing.T) {
			home, _, _ := recordedHomes(t)
			writeThread(t, home, selected, "", tc.rows, 2*time.Hour)
			if tc.other != "" {
				writeThread(t, home, laterThread, "", tc.other, time.Hour)
			}
			s := newServer(config{Harness: harness.NativeCodex, RolloutMaxBytes: 1 << 20}, false)
			if got := s.waitingFor(); got != tc.want {
				t.Errorf("waits for %q, want %q", got, tc.want)
			}
			if _, _, err := s.observeCodexTurn(); err == nil {
				t.Error("the stop would go on")
			}
		})
	}
}
