package packages_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
	"github.com/andrewmccall/sproozi/internal/packages"
)

const (
	testPypiHost  = "pypi.org"
	testMethodGet = "GET"
)

const (
	pythonFilesHost   = "files.pythonhosted.org"
	demoToolIndexPath = "/simple/demo-tool/"
)

func testScope(data []byte) sprooziv1alpha1.PackagesInstallScope {
	h := sha256.Sum256(data)
	return sprooziv1alpha1.PackagesInstallScope{Ecosystems: []sprooziv1alpha1.PackageEcosystem{sprooziv1alpha1.PackageEcosystemPyPI}, MaxDownloadBytes: 1024, Artifacts: []sprooziv1alpha1.PackageArtifact{{Name: "demo-tool", Version: "1.0.0", SHA256: hex.EncodeToString(h[:]), Filename: "demo_tool-1.0.0-py3-none-any.whl"}}}
}

func TestAuthorizePathOnlyAllowsExactMetadataAndWheel(t *testing.T) {
	scope := testScope([]byte("wheel"))
	for _, tc := range []struct {
		name, method, host, path string
		allowed                  bool
	}{
		{"metadata", testMethodGet, testPypiHost, demoToolIndexPath, true},
		{"unnormalized metadata", testMethodGet, testPypiHost, "/simple/Demo_Tool/", false},
		{"wheel", testMethodGet, pythonFilesHost, "/packages/aa/demo_tool-1.0.0-py3-none-any.whl", true},
		{"wrong version", testMethodGet, pythonFilesHost, "/packages/demo_tool-2.0.0-py3-none-any.whl", false},
		{"source", testMethodGet, pythonFilesHost, "/packages/demo_tool-1.0.0.tar.gz", false},
		{"search", testMethodGet, testPypiHost, "/search?q=demo-tool", false},
		{"post", "POST", testPypiHost, demoToolIndexPath, false},
		{"wrong host", testMethodGet, "evil.example", demoToolIndexPath, false},
	} {
		d := packages.AuthorizePath(scope, packages.Request{Method: tc.method, Host: tc.host, Path: tc.path})
		if d.Allowed != tc.allowed {
			t.Errorf("%s allowed=%v reason=%q, want %v", tc.name, d.Allowed, d.Reason, tc.allowed)
		}
	}
}

func TestVerifyArtifactBoundsAndDigest(t *testing.T) {
	data := []byte("wheel-bytes")
	scope := testScope(data)
	a := &scope.Artifacts[0]
	got, err := packages.VerifyArtifact(scope, a, bytes.NewReader(data))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("VerifyArtifact() = %q, %v", got, err)
	}
	if _, err := packages.VerifyArtifact(scope, a, strings.NewReader("wrong")); err == nil {
		t.Fatal("digest mismatch was accepted")
	}
	scope.MaxDownloadBytes = 3
	if _, err := packages.VerifyArtifact(scope, a, bytes.NewReader(data)); err == nil {
		t.Fatal("oversized artifact was accepted")
	}
}

const (
	demoWheel    = "demo_tool-1.0.0-py3-none-any.whl"
	demoWheelURL = "https://files.pythonhosted.org/packages/x/" + demoWheel
)

// servedLinks returns the page's anchors, one per line as the page has them.
func servedLinks(page []byte) []string {
	var links []string
	for line := range strings.Lines(string(page)) {
		if strings.Contains(line, "<a") {
			links = append(links, strings.TrimSpace(line))
		}
	}
	return links
}

func TestLockedIndexPageServesOnlyLockedFiles(t *testing.T) {
	scope := testScope([]byte("wheel"))
	digest := "#sha256=" + scope.Artifacts[0].SHA256
	want := `<a href="` + demoWheelURL + digest + `">` + demoWheel + `</a><br>`
	locked := `<a href="` + demoWheelURL + digest + `">wheel</a>`
	for _, tc := range []struct{ name, page, want string }{
		{"locked link", locked, want},
		{"link without a digest gets the lock's", `<a href="` + demoWheelURL + `">wheel</a>`, want},
		{"other attributes before href", `<a class=">" href='` + demoWheelURL + `'>wheel</a>`, want},
		{"other version", locked + `<a href="https://files.pythonhosted.org/packages/x/demo_tool-2.0.0-py3-none-any.whl">x</a>`, want},
		{"source distribution", `<a href="https://files.pythonhosted.org/packages/x/demo_tool-1.0.0.tar.gz">x</a>` + locked, want},
		{"unlisted link on another host", locked + `<a href="http://user@evil.example/x.whl?q=1">x</a>`, want},
		{"unlisted link that does not parse", locked + `<a href="https://%zz/other.whl">x</a><a>y</a>`, want},
		{"link in a comment", locked + `<!-- <a href="https://evil.example/` + demoWheel + `">x</a> -->`, want},
		{"Python requirement and yanked mark",
			`<a href="` + demoWheelURL + `" data-requires-python="&gt;=3.6" data-yanked="broken &quot;&gt;&lt;a href=x&gt;">wheel</a>`,
			`<a href="` + demoWheelURL + digest + `" data-requires-python="&gt;=3.6" data-yanked="broken &#34;&gt;&lt;a href=x&gt;">` + demoWheel + `</a><br>`},
		{"yanked without a reason", `<a href="` + demoWheelURL + `" data-yanked>wheel</a>`,
			`<a href="` + demoWheelURL + digest + `" data-yanked="">` + demoWheel + `</a><br>`},
		{"attributes that name files the policy does not serve",
			`<a href="` + demoWheelURL + `" data-core-metadata="sha256=aa" data-dist-info-metadata="true" data-gpg-sig="true" data-provenance="https://x">wheel</a>`, want},
	} {
		page, err := packages.LockedIndexPage(scope, strings.NewReader(tc.page))
		if links := servedLinks(page); err != nil || len(links) != 1 || links[0] != tc.want {
			t.Errorf("%s: links = %q, %v\nwant %q", tc.name, links, err, tc.want)
		}
	}
}

func TestLockedIndexPageServesTheLockedFilesTheRegistryHas(t *testing.T) {
	scope := testScope([]byte("wheel"))
	absent := scope.Artifacts[0]
	absent.Version, absent.Filename = "3.0.0", "demo_tool-3.0.0-py3-none-any.whl"
	scope.Artifacts = append(scope.Artifacts, absent)
	page, err := packages.LockedIndexPage(scope, strings.NewReader(`<a href="`+demoWheelURL+`">wheel</a>`))
	if err != nil || len(servedLinks(page)) != 1 || strings.Contains(string(page), absent.Filename) {
		t.Fatalf("page with one of two locked files = %q, %v", page, err)
	}
	for _, body := range []string{"", `<a href="https://files.pythonhosted.org/packages/x/other-1.0.whl">other</a>`} {
		if page, err := packages.LockedIndexPage(scope, strings.NewReader(body)); !errors.Is(err, packages.ErrNoLockedFile) || page != nil {
			t.Errorf("page without a locked file %q = %q, %v", body, page, err)
		}
	}
}

func TestLockedIndexPageRefusesABadLinkToALockedFile(t *testing.T) {
	scope := testScope([]byte("wheel"))
	good := `<a href="` + demoWheelURL + `">wheel</a>`
	for name, href := range map[string]string{
		"not https":         "http://files.pythonhosted.org/packages/x/" + demoWheel,
		"another host":      "https://evil.example/" + demoWheel,
		"another port":      "https://files.pythonhosted.org:8443/packages/x/" + demoWheel,
		"relative":          "../../packages/x/" + demoWheel,
		"user info":         "https://user:secret@files.pythonhosted.org/packages/x/" + demoWheel,
		"query":             demoWheelURL + "?x=1",
		"path above itself": "https://files.pythonhosted.org/packages/../" + demoWheel,
		"does not parse":    "https://%zz/packages/x/" + demoWheel,
		"another digest":    demoWheelURL + "#sha256=" + strings.Repeat("a", 64),
		"another algorithm": demoWheelURL + "#md5=" + strings.Repeat("a", 32),
	} {
		page, err := packages.LockedIndexPage(scope, strings.NewReader(good+`<a href="`+href+`">wheel</a>`))
		if err == nil || page != nil || errors.Is(err, packages.ErrNoLockedFile) || errors.Is(err, packages.ErrIndexUnread) {
			t.Errorf("%s: page = %q, error %v", name, page, err)
		}
	}
}

func TestLockedIndexPageNeedsTheWholePage(t *testing.T) {
	scope := testScope([]byte("wheel"))
	page := `<a href="` + demoWheelURL + `">wheel</a>`
	scope.MaxDownloadBytes = int64(len(page))
	if _, err := packages.LockedIndexPage(scope, strings.NewReader(page)); err != nil {
		t.Fatalf("page at the limit refused: %v", err)
	}
	if got, err := packages.LockedIndexPage(scope, strings.NewReader(page+"\n")); err == nil || got != nil {
		t.Fatalf("page over the limit = %q, %v", got, err)
	}
	scope.MaxDownloadBytes = 1024
	cut := io.MultiReader(strings.NewReader(page), iotest.ErrReader(io.ErrUnexpectedEOF))
	if got, err := packages.LockedIndexPage(scope, cut); !errors.Is(err, packages.ErrIndexUnread) || got != nil {
		t.Fatalf("page cut short = %q, %v", got, err)
	}
}

func TestValidateScopeRequiresCompleteLock(t *testing.T) {
	scope := testScope([]byte("wheel"))
	scope.Artifacts[0].Dependencies = []sprooziv1alpha1.PackageDependency{{Name: "missing", Version: "1.0"}}
	if err := packages.ValidateScope(scope); err == nil {
		t.Fatal("accepted incomplete dependency lock")
	}
	scope.Artifacts = append(scope.Artifacts, sprooziv1alpha1.PackageArtifact{Name: "missing", Version: "1.0", Filename: "missing-1.0-py3-none-any.whl", SHA256: strings.Repeat("a", 64)})
	if err := packages.ValidateScope(scope); err != nil {
		t.Fatalf("complete lock rejected: %v", err)
	}
}
