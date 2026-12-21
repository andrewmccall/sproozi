package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/strictjson"
)

func marshalManifest(m stored) ([]byte, error) {
	m, err := m.named(func(name string) (string, error) { return encodeName(name), nil })
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(m)
	if err == nil && len(data) > maxListing {
		err = fmt.Errorf("%w: the list of its files", ErrByteLimit)
	}
	return data, err
}

// parseManifest reads and checks what a stored workspace says it holds.
func parseManifest(data []byte) (stored, error) {
	var m stored
	if err := strictjson.Decode(data, 8, &m); err != nil {
		return m, fmt.Errorf("workspace: manifest: %w", err)
	}
	m, err := m.named(decodeName)
	if err != nil {
		return m, err
	}
	if m.Version != storedVersion || (m.Format != sha1Format && m.Format != sha256Format) || !oid(m.Head, m.Format) ||
		!oid(m.Index, m.Format) || m.Pack <= 0 || len(m.Exclude) > maxExclude {
		return m, errors.New("workspace: invalid manifest")
	}
	if err := m.checkRefs(); err != nil {
		return m, err
	}
	rules := newFileRules()
	for _, f := range m.Files {
		if err := rules.accept(f, math.MaxInt64); err != nil {
			return m, err
		}
	}
	return m, nil
}

// checkRefs checks the references and that HEAD's branch is one of them.
func (m stored) checkRefs() error {
	names, branch, seen := 0, m.Branch == "", make(map[string]bool, len(m.Refs))
	for _, ref := range m.Refs {
		if !oid(ref.ID, m.Format) || seen[ref.Name] || !strings.HasPrefix(ref.Name, "refs/") || strings.ContainsFunc(ref.Name, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return errors.New("workspace: invalid Git reference")
		}
		seen[ref.Name] = true
		names += len(ref.Name)
		branch = branch || ref.Name == m.Branch && ref.ID == m.Head && strings.HasPrefix(m.Branch, "refs/heads/")
	}
	if !branch {
		return errors.New("workspace: HEAD branch identity mismatch")
	}
	if len(m.Refs) > maxRefs || names > maxListing/8 {
		return errors.New("workspace: too many Git references")
	}
	return nil
}

// fileRules decide which files a stored workspace holds. A capture asks them before
// it takes a file, and a restore before it writes one, so that a capture never
// writes what a restore refuses.
type fileRules struct {
	seen, parents map[string]bool
	// listed is how much of the manifest the paths take at most.
	listed int
}

func newFileRules() *fileRules {
	return &fileRules{seen: map[string]bool{}, parents: map[string]bool{}}
}

// accept takes f, of at most room bytes, or says as a *refusal why it can't.
func (r *fileRules) accept(f workingFile, room int64) error {
	switch {
	case !validPath(f.Path) || f.Size < 0 || f.Mode < 0 || f.Mode > 0o777:
		return &refusal{f.Path, reasonName}
	case f.Size > room:
		return &refusal{f.Path, reasonTooLarge + ", " + mebibytes(f.Size)}
	case len(r.seen) == maxEntries || r.listed+len(f.Path) > maxListing/16:
		return &refusal{f.Path, reasonTooMany}
	case r.seen[f.Path] || r.parents[f.Path]:
		return &refusal{f.Path, reasonAlias}
	}
	for parent := path.Dir(f.Path); parent != "."; parent = path.Dir(parent) {
		if r.seen[parent] {
			return &refusal{f.Path, reasonAlias}
		}
	}
	for parent := path.Dir(f.Path); parent != "." && !r.parents[parent]; parent = path.Dir(parent) {
		r.parents[parent] = true
	}
	r.seen[f.Path] = true
	r.listed += len(f.Path)
	return nil
}

// next reads the next part, which must have that name and, unless it is
// negative, that size.
func (s Source) next(name string, size int64) (int64, io.Reader, error) {
	got, n, body, err := s()
	if errors.Is(err, io.EOF) {
		return 0, nil, errors.New("workspace: incomplete archive")
	}
	if err != nil {
		return 0, nil, err
	}
	if got != name || size >= 0 && n != size {
		return 0, nil, fmt.Errorf("workspace: unexpected archive entry %q", got)
	}
	return n, body, nil
}

// each reads a stored workspace and passes its pack and then each file on, which
// read them to their end.
func (s Source) each(start func(stored) error, pack func(io.Reader) error, file func(workingFile, io.Reader) error) (stored, error) {
	size, body, err := s.next(manifestPart, -1)
	if err != nil {
		return stored{}, err
	}
	if size > maxListing {
		return stored{}, errors.New("workspace: the manifest is too large")
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return stored{}, err
	}
	m, err := parseManifest(data)
	if err != nil {
		return m, err
	}
	if err = start(m); err != nil {
		return m, err
	}
	if _, body, err = s.next(packPart, m.Pack); err != nil {
		return m, err
	}
	if err = pack(body); err != nil {
		return m, err
	}
	for i, f := range m.Files {
		if _, body, err = s.next(filePart(i), f.Size); err != nil {
			return m, err
		}
		if err = file(f, body); err != nil {
			return m, err
		}
	}
	return m, nil
}

// Check reads a stored workspace without writing it anywhere. Only Publish checks
// its Git objects.
func Check(source Source) (Metadata, error) {
	discard := func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }
	m, err := source.each(func(stored) error { return nil }, discard,
		func(_ workingFile, r io.Reader) error { return discard(r) })
	return m.metadata(), err
}

// Publish writes a stored workspace to target, which must not exist and whose
// parent must be a trusted directory without other writers. It appears only once
// it is complete. The caller bounds what source gives; no object of Git's may
// unpack to more than maxBytes. No configuration or hook of the original
// repository is installed. Git's time and memory are not bounded here: a caller
// with an untrusted archive passes a context with a deadline.
func Publish(ctx context.Context, source Source, target string, maxBytes int64) (Metadata, error) {
	parent, target, err := restoreDestination(target)
	if err != nil {
		return Metadata{}, err
	}
	staging, err := privatefs.TempDir(parent, ".sproozi-workspace-restore-")
	if err != nil {
		return Metadata{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	repo := filepath.Join(staging, "repo")
	// A Kubernetes fsGroup parent adds setgid to a new directory.
	for _, dir := range []string{staging, repo} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return Metadata{}, err
		}
		if err = os.Chmod(dir, 0o700); err != nil {
			return Metadata{}, err
		}
	}
	g := gitRunner{home: staging, limit: maxListing}
	var m stored
	var tracked []string
	m, err = source.each(func(m stored) error {
		_, err := g.run(ctx, repo, "init", quietFlag, "--template=", "--object-format="+m.Format)
		return err
	}, func(pack io.Reader) error {
		return g.stream(ctx, repo, pack, io.Discard, "index-pack", "--stdin", "--strict", "--threads=1")
	}, func(f workingFile, body io.Reader) error {
		name, err := f.create(repo, body)
		if f.Tracked && err == nil {
			tracked = append(tracked, name)
		}
		return err
	})
	if err != nil {
		return Metadata{}, err
	}
	if err = publishGit(ctx, g, repo, m, tracked, maxBytes); err != nil {
		return Metadata{}, err
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return Metadata{}, errors.New("workspace: destination appeared during restore")
	}
	return m.metadata(), os.Rename(repo, target)
}

// caseSuffix and a number follow the first part of a path that differs only in case from
// one that is there already.
const (
	caseSuffix = ".case"
	maxCase    = 100
)

func restoreDestination(target string) (string, string, error) {
	target, err := filepath.Abs(target)
	if err != nil {
		return "", "", err
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return "", "", errors.New("workspace: destination must not exist")
	}
	parent := filepath.Dir(target)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return "", "", err
	}
	if _, reparse, inspectErr := inspectFilesystemPath(parent, parentInfo); inspectErr != nil {
		return "", "", inspectErr
	} else if reparse {
		return "", "", errors.New("workspace: restore parent must not be a reparse point")
	}
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", "", err
	}
	return canonical, filepath.Join(canonical, filepath.Base(target)), nil
}

// create writes f, which is the first of that path. Where names that differ only in case
// are the same one, as on macOS and Windows, a later one goes below a directory, or is
// a file, with caseSuffix, so that neither is lost. It gives the name f has in repo.
func (f workingFile) create(repo string, body io.Reader) (string, error) {
	var name string
	var file *os.File
	var err error
	at := f.Path
	for i, suffix := 1, ""; i <= maxCase; i++ {
		top, rest, _ := strings.Cut(at, "/")
		name = filepath.Join(repo, top+suffix, filepath.FromSlash(rest))
		if err = os.MkdirAll(filepath.Dir(name), 0o700); err == nil {
			file, err = os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(f.Mode)|0o200)
		}
		if errors.Is(err, syscall.EILSEQ) && at == f.Path {
			// macOS holds no name that isn't UTF-8.
			at = encodeName(f.Path)
			i--
			continue
		}
		// The name is taken, or a file is where a directory has to be.
		if !errors.Is(err, fs.ErrExist) && !errors.Is(err, syscall.ENOTDIR) {
			break
		}
		suffix = caseSuffix + strconv.Itoa(i+1)
	}
	if err != nil {
		return "", err
	}
	_, err = io.Copy(file, body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	restored, err := filepath.Rel(repo, name)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(restored), os.Chmod(name, os.FileMode(f.Mode))
}

// addTracked adds the tracked files whose content no history holds to the index, as
// intent to add, so that Git tracks them again. Each is named as it was restored, which
// a case-insensitive disk may have changed, and is no pattern.
func addTracked(ctx context.Context, g gitRunner, repo string, restored []string) error {
	var names bytes.Buffer
	for _, name := range restored {
		if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(name))); err == nil {
			names.WriteString(name + "\x00")
		}
	}
	if names.Len() == 0 {
		return nil
	}
	return g.stream(ctx, repo, &names, io.Discard, "--literal-pathspecs", "add", "--intent-to-add", "--force",
		"--pathspec-from-file=-", "--pathspec-file-nul", "--")
}

// publishGit checks the objects of a repository that has nothing else yet, and
// sets its references, HEAD and index.
func publishGit(ctx context.Context, g gitRunner, repo string, m stored, tracked []string, maxBytes int64) error {
	var tips, packed strings.Builder
	tips.WriteString(m.Head + "\n" + m.Index + "\n")
	for _, ref := range m.Refs {
		tips.WriteString(ref.ID + "\n")
		packed.WriteString(ref.ID + " " + ref.Name + "\n")
	}
	if _, err := checkRepository(ctx, g, repo, m, []byte(tips.String()), maxBytes, false); err != nil {
		return err
	}
	// Git reads the references back from the one file that can hold each name that it
	// listed, on any disk, and passes over one that it would not have listed.
	if err := os.WriteFile(filepath.Join(repo, gitDir, "packed-refs"), []byte(packed.String()), 0o600); err != nil {
		return err
	}
	listed, err := listRefs(func(a ...string) ([]byte, error) { return g.run(ctx, repo, a...) })
	if err != nil {
		return err
	}
	byName := func(a, b storedRef) int { return strings.Compare(a.Name, b.Name) }
	if want := slices.SortedFunc(slices.Values(m.Refs), byName); !slices.Equal(slices.SortedFunc(slices.Values(listed), byName), want) {
		return errors.New("workspace: Git refuses a reference")
	}
	commands := [][]string{{"update-ref", "--no-deref", headRef, m.Head}}
	if m.Branch != "" {
		commands = [][]string{{"symbolic-ref", headRef, m.Branch}}
	}
	commands = append(commands, []string{"read-tree", m.Index})
	// Safe local defaults, never the source's configuration.
	for _, setting := range [][2]string{{"core.hooksPath", os.DevNull}, {"core.fsmonitor", gitFalse}, {"core.autocrlf", gitFalse},
		{"core.fileMode", "true"}, {"core.ignoreCase", gitFalse}} {
		commands = append(commands, []string{"config", "--local", setting[0], setting[1]})
	}
	for _, command := range commands {
		if _, err := g.run(ctx, repo, command...); err != nil {
			return err
		}
	}
	if err := addTracked(ctx, g, repo, tracked); err != nil {
		return err
	}
	info := filepath.Join(repo, gitDir, "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "exclude"), []byte(m.Exclude), 0o600)
}
