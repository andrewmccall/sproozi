// Package packages contains the fail-closed policy and artifact checks for the
// packages.install capability. It deliberately has no network client: callers
// must validate a request before forwarding it and verify bytes before serving
// them to a sandbox.
package packages

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	sprooziv1alpha1 "github.com/andrewmccall/sproozi/api/v1alpha1"
)

const (
	pypiHost  = "pypi.org"
	methodGet = "GET"
)

const (
	pythonFilesHost = "files.pythonhosted.org"
)

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Request is the small, parsed portion of a PyPI request that policy can trust.
type Request struct {
	Method string
	Host   string
	Path   string
}

// Decision explains a package request denial without including credentials or
// arbitrary upstream data.
type Decision struct {
	Allowed  bool
	Reason   string
	Artifact *sprooziv1alpha1.PackageArtifact
}

// ValidateScope checks the administrator-provided lock before any request is
// accepted. Every dependency must itself be an exact artifact entry.
func ValidateScope(scope sprooziv1alpha1.PackagesInstallScope) error {
	if !containsEcosystem(scope.Ecosystems, sprooziv1alpha1.PackageEcosystemPyPI) || scope.AllowSourceBuilds || scope.MaxDownloadBytes <= 0 {
		return fmt.Errorf("ecosystems must list pypi, allowSourceBuilds must be false and maxDownloadBytes must be positive")
	}
	seen := map[string]struct{}{}
	for i := range scope.Artifacts {
		a := &scope.Artifacts[i]
		if !validArtifact(a) {
			return fmt.Errorf("artifact %q is invalid", a.Name)
		}
		key := a.Name + "@" + a.Version
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate artifact %s", key)
		}
		seen[key] = struct{}{}
	}
	for _, a := range scope.Artifacts {
		for _, dep := range a.Dependencies {
			name, err := normalizeName(dep.Name)
			if err != nil || name != dep.Name || dep.Version == "" {
				return fmt.Errorf("dependency %q is invalid", dep.Name)
			}
			if _, ok := seen[dep.Name+"@"+dep.Version]; !ok {
				return fmt.Errorf("dependency %s@%s is not locked", dep.Name, dep.Version)
			}
		}
	}
	return nil
}

// normalizeName applies the PEP 503 canonicalization used by the simple API.
func normalizeName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.Trim(name, "-")
	name = regexp.MustCompile(`[-_.]+`).ReplaceAllString(name, "-")
	if name == "" || len(name) > 128 || strings.ContainsAny(name, `/\\`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("invalid package name")
	}
	return name, nil
}

// AuthorizePath allows only the pinned PyPI simple metadata path or one exact
// wheel path from the policy. It rejects query strings, fragments, redirects,
// source distributions, uploads, searches, and arbitrary CDN paths.
func AuthorizePath(scope sprooziv1alpha1.PackagesInstallScope, req Request) Decision {
	if req.Method != methodGet && req.Method != "HEAD" {
		return Decision{Reason: "method_not_allowed"}
	}
	if req.Host != pypiHost && req.Host != pythonFilesHost {
		return Decision{Reason: "host_not_allowed"}
	}
	if !containsEcosystem(scope.Ecosystems, sprooziv1alpha1.PackageEcosystemPyPI) || scope.AllowSourceBuilds || scope.MaxDownloadBytes <= 0 {
		return Decision{Reason: "package_scope_unavailable"}
	}
	if strings.ContainsAny(req.Path, "?#") || strings.Contains(req.Path, "..") {
		return Decision{Reason: "ambiguous_path"}
	}
	if after, ok := strings.CutPrefix(req.Path, "/simple/"); ok {
		name := strings.TrimSuffix(after, "/")
		normalized, err := normalizeName(name)
		if err != nil || normalized != name {
			return Decision{Reason: "package_metadata_not_normalized"}
		}
		if !hasArtifactName(scope.Artifacts, normalized) {
			return Decision{Reason: "package_not_allowlisted"}
		}
		return Decision{Allowed: true}
	}
	if a := lockedArtifact(scope, req.Path); a != nil {
		if !validArtifact(a) {
			return Decision{Reason: "artifact_policy_invalid"}
		}
		return Decision{Allowed: true, Artifact: a}
	}
	return Decision{Reason: "artifact_not_allowlisted"}
}

// VerifyArtifact reads at most MaxDownloadBytes+1 bytes and verifies the exact
// configured wheel digest. No bytes are returned when the check fails.
func VerifyArtifact(scope sprooziv1alpha1.PackagesInstallScope, artifact *sprooziv1alpha1.PackageArtifact, r io.Reader) ([]byte, error) {
	if artifact == nil || scope.MaxDownloadBytes <= 0 || !validArtifact(artifact) {
		return nil, fmt.Errorf("artifact policy is invalid")
	}
	limit := scope.MaxDownloadBytes
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read artifact: %w", err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("artifact exceeds download limit")
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != artifact.SHA256 {
		return nil, fmt.Errorf("artifact digest mismatch")
	}
	return b, nil
}

// ErrIndexUnread means the registry's page could not be read to its end.
var ErrIndexUnread = errors.New("registry page could not be read")

// ErrNoLockedFile means the registry's page lists none of the locked wheels.
var ErrNoLockedFile = errors.New("registry page lists no locked file")

// LockedIndexPage reads a PyPI simple-index page (PEP 503) and returns a new
// page that links only the locked wheels found on it. A registry page lists
// every file of every release, so a link to anything else is left out, however
// odd it is. A link to a locked wheel must be one the gateway would serve, and
// its digest, when it has one, must be the lock's; otherwise there is no page.
func LockedIndexPage(scope sprooziv1alpha1.PackagesInstallScope, r io.Reader) ([]byte, error) {
	if scope.MaxDownloadBytes <= 0 {
		return nil, fmt.Errorf("package scope is invalid")
	}
	limited := &io.LimitedReader{R: r, N: scope.MaxDownloadBytes + 1}
	tokens := html.NewTokenizer(limited)
	var links strings.Builder
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		if token := tokens.Token(); token.DataAtom == atom.A {
			link, err := lockedLink(scope, token.Attr)
			if err != nil {
				return nil, err
			}
			links.WriteString(link)
		}
	}
	if limited.N <= 0 {
		return nil, fmt.Errorf("registry page exceeds the download limit")
	}
	if !errors.Is(tokens.Err(), io.EOF) {
		return nil, fmt.Errorf("%w: %w", ErrIndexUnread, tokens.Err())
	}
	if links.Len() == 0 {
		return nil, ErrNoLockedFile
	}
	return []byte(indexPageStart + links.String() + indexPageEnd), nil
}

const (
	indexPageStart = `<!DOCTYPE html>
<html>
<head><meta name="pypi:repository-version" content="1.0"><title>Locked files</title></head>
<body>
`
	indexPageEnd = "</body>\n</html>\n"
)

// lockedLink writes the link to serve for one registry link, or nothing when
// it is not to a locked wheel. It keeps the Python requirement and the yanked
// mark (PEP 592). It drops the rest: the metadata attributes (PEP 658 and 714)
// make pip ask for a .metadata file, which the policy does not serve.
func lockedLink(scope sprooziv1alpha1.PackagesInstallScope, attributes []html.Attribute) (string, error) {
	var href, kept string
	for _, attribute := range attributes {
		switch attribute.Key {
		case "href":
			href = attribute.Val
		case "data-requires-python", "data-yanked":
			kept += fmt.Sprintf(` %s="%s"`, attribute.Key, html.EscapeString(attribute.Val))
		}
	}
	u, err := url.Parse(href)
	if err != nil {
		if slices.ContainsFunc(scope.Artifacts, func(a sprooziv1alpha1.PackageArtifact) bool {
			return a.Filename != "" && strings.Contains(href, a.Filename)
		}) {
			return "", fmt.Errorf("link to a locked file is malformed")
		}
		return "", nil
	}
	artifact := lockedArtifact(scope, u.Path)
	if artifact == nil {
		return "", nil
	}
	if u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		!AuthorizePath(scope, Request{Method: methodGet, Host: u.Host, Path: u.Path}).Allowed {
		return "", fmt.Errorf("link to a locked file is outside the approved registry")
	}
	digest := "sha256=" + artifact.SHA256
	if u.Fragment != "" && u.Fragment != digest {
		return "", fmt.Errorf("digest of a locked file does not match the lock")
	}
	u.Fragment, u.RawFragment = digest, ""
	return fmt.Sprintf("<a href=\"%s\"%s>%s</a><br>\n",
		html.EscapeString(u.String()), kept, html.EscapeString(artifact.Filename)), nil
}

// lockedArtifact returns the locked wheel that path names, or nil.
func lockedArtifact(scope sprooziv1alpha1.PackagesInstallScope, path string) *sprooziv1alpha1.PackageArtifact {
	for i := range scope.Artifacts {
		if a := &scope.Artifacts[i]; a.Filename != "" && strings.HasSuffix(path, "/"+a.Filename) {
			return a
		}
	}
	return nil
}

func validArtifact(a *sprooziv1alpha1.PackageArtifact) bool {
	name, err := normalizeName(a.Name)
	return err == nil && name == a.Name && validVersion(a.Version) && validFilename(a.Filename) && digestPattern.MatchString(a.SHA256)
}

func validVersion(value string) bool {
	if value == "" || len(value) > 128 || strings.ContainsAny(value, "/\\?#\x00\r\n") {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func validFilename(value string) bool {
	if value == "" || len(value) > 255 || strings.ContainsAny(value, "/\\?#\x00\r\n") {
		return false
	}
	return strings.HasSuffix(strings.ToLower(value), ".whl")
}

func hasArtifactName(artifacts []sprooziv1alpha1.PackageArtifact, name string) bool {
	for i := range artifacts {
		if artifacts[i].Name == name && validArtifact(&artifacts[i]) {
			return true
		}
	}
	return false
}

func containsEcosystem(ecosystems []sprooziv1alpha1.PackageEcosystem, want sprooziv1alpha1.PackageEcosystem) bool {
	return slices.Contains(ecosystems, want)
}
