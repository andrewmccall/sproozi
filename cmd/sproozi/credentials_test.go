package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/localsetup"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// "credentials set" with an unknown name lists each accepted name once, though
// copilot is both an agent and a provider.
func TestCredentialsSetNamesEachAcceptedNameOnce(t *testing.T) {
	q := &options{verb: verbSet, operand: "unknown-agent"}
	_, err := q.credentialsCommand(t.Context(), localsetup.Layout{}, localsetup.Installation{})
	if err == nil {
		t.Fatal("an unknown agent or provider was accepted")
	}
	message := err.Error()
	_, list, ok := strings.Cut(message, "credentials set takes ")
	if !ok {
		t.Fatalf("usage error names no accepted names: %q", message)
	}
	seen := map[string]bool{}
	for name := range strings.SplitSeq(list, ", ") {
		if seen[name] {
			t.Errorf("usage error names %q twice: %q", name, message)
		}
		seen[name] = true
	}
	for _, name := range append(harness.ManagedKindNames(), credentialProviders...) {
		if !seen[name] {
			t.Errorf("usage error leaves out %q: %q", name, message)
		}
	}
}

// The credentials help names every accepted name, from the same list.
func TestCredentialsHelpNamesEachAcceptedName(t *testing.T) {
	for _, c := range commands {
		if c.name != cmdCredentials {
			continue
		}
		for _, name := range credentialNames() {
			if !strings.Contains(c.about, name) {
				t.Errorf("credentials help leaves out %q: %q", name, c.about)
			}
		}
		return
	}
	t.Fatal("no credentials command")
}

// An installed harness this release does not know uses no stored
// credential: "credentials list" names it under no provider.
func TestCredentialsListAttributesNoProviderToAnUnknownHarness(t *testing.T) {
	inst := localsetup.Installation{Harnesses: []localsetup.Harness{
		{Harness: harness.NativeKind("not-registered"), Credential: "/credentials/openai"},
		{Harness: harness.NativeCodex, Credential: "/credentials/openai"},
	}}
	q := &options{verb: verbList}
	p, err := q.credentialsCommand(t.Context(), localsetup.Layout{Root: testutil.PrivateDir(t)}, inst)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p.(credentialReport) {
		for _, h := range e.Harnesses {
			if h == "not-registered" {
				t.Errorf("provider %q lists the unknown harness", e.Provider)
			}
		}
		if e.Provider == providerOpenAI && !slices.Contains(e.Harnesses, string(harness.NativeCodex)) {
			t.Errorf("openai lists %v; want codex", e.Harnesses)
		}
	}
}

// A key the provider rejects never replaces the stored one, and the error
// names the command that does replace it.
func TestCredentialsSetKeepsTheStoredKeyWhenTheProviderRejectsTheNewOne(t *testing.T) {
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer provider.Close()
	root := testutil.PrivateDir(t)
	l := localsetup.Layout{Root: root}
	if err := privatefs.EnsureDir(l.Credentials()); err != nil {
		t.Fatal(err)
	}
	if err := privatefs.Replace(l.Credentials(), "openai", []byte("sk-working-key\n")); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(root, "ca.pem")
	if err := testutil.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE",
		Bytes: provider.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	typo := filepath.Join(root, "typo")
	if err := testutil.WriteFile(typo, []byte("sk-typo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst := localsetup.Installation{Harnesses: []localsetup.Harness{{Harness: harness.NativeCodex,
		Credential: filepath.Join(l.Credentials(), "openai"), ProviderURL: provider.URL, ProviderCAFile: ca}}}
	q := &options{verb: verbSet, operand: "codex", credentialFile: typo}
	_, err := q.credentialsCommand(t.Context(), l, inst)
	if err == nil {
		t.Fatal("a key the provider rejected was accepted")
	}
	stored, _ := os.ReadFile(filepath.Join(l.Credentials(), "openai"))
	if got := strings.TrimSpace(string(stored)); got != "sk-working-key" {
		t.Errorf("stored key after the rejected set is %q, not the working key", got)
	}
	message := explain(err)
	if !strings.Contains(message, "nothing was saved") || !strings.Contains(message, "sproozi credentials set codex") {
		t.Errorf("rejection does not say nothing was saved and name credentials set: %q", message)
	}
}
