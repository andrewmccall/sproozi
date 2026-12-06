package localsetup

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
)

// init with a new key the provider rejects keeps the stored key, says nothing
// was saved and names a command that exists.
func TestInitKeepsTheStoredKeyWhenTheProviderRejectsTheNewOne(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer provider.Close()
	l, inst := testInstallation(t)
	inst.Harnesses[0].ProviderURL = provider.URL
	if err := privatefs.Replace(l.Credentials(), "openai", []byte("sk-working-key\n")); err != nil {
		t.Fatal(err)
	}
	i := &installer{l: l, inst: inst, o: Options{Harness: harness.NativeCodex, CheckCredential: true,
		Progress: io.Discard, Credential: CredentialInput{Stdin: strings.NewReader("sk-typo")}}}
	err := i.prepareHarness(t.Context())
	if err == nil {
		t.Fatal("a key the provider rejected was accepted")
	}
	if !strings.Contains(err.Error(), "nothing was saved") || !strings.Contains(err.Error(), `"sproozi init"`) {
		t.Errorf("rejection does not say nothing was saved and name init: %v", err)
	}
	stored, _ := os.ReadFile(filepath.Join(l.Credentials(), "openai"))
	if got := strings.TrimSpace(string(stored)); got != "sk-working-key" {
		t.Errorf("stored key after the rejected init is %q, not the working key", got)
	}
}
