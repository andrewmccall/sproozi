package manifests_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/localsetup"
)

// A session moves between a local installation and a cluster only when both
// approve the same instructions; otherwise the executor answers a bare
// "denied". The getting-started example therefore ships init's defaults.
func TestClusterSessionsExampleMatchesALocalInstallation(t *testing.T) {
	example := filepath.Join(repoRoot(t), "examples", "cluster-sessions")
	docs := decodeFile(t, filepath.Join(example, "runtime.yaml"))
	templates := objectsOfKind(docs, "AgentTemplate")
	if len(templates) != 1 {
		t.Fatalf("want one AgentTemplate, got %d", len(templates))
	}
	if got := field(templates[0], "spec")["instructions"]; got != localsetup.DefaultInstructions {
		t.Errorf("the template's instructions differ from sproozi init's:\n%v\n%s", got, localsetup.DefaultInstructions)
	}
	data, err := os.ReadFile(filepath.Join(example, "profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		Namespace         string `json:"namespace"`
		TemplateName      string `json:"templateName"`
		InstructionDigest string `json:"instructionDigest"`
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(localsetup.DefaultInstructions))
	if want := hex.EncodeToString(digest[:]); profile.InstructionDigest != want {
		t.Errorf("profile.json instructionDigest is %s, want %s", profile.InstructionDigest, want)
	}
	if profile.TemplateName != metadataName(templates[0]) || profile.Namespace != metadataNamespace(templates[0]) {
		t.Errorf("profile.json names template %s/%s, but the example's is %s/%s", profile.Namespace, profile.TemplateName,
			metadataNamespace(templates[0]), metadataName(templates[0]))
	}
}
