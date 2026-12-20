package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/strictjson"
)

func marshalManifest(m stored) ([]byte, error) {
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
	if m.Version != storedVersion || (m.Format != sha1Format && m.Format != sha256Format) || !oid(m.Head, m.Format) ||
		!oid(m.Index, m.Format) || m.Pack <= 0 || len(m.Exclude) > maxExclude || len(m.Refs) > maxRefs || len(m.Files) > maxEntries {
		return m, errors.New("workspace: invalid manifest")
	}
	branch := m.Branch == ""
	for _, ref := range m.Refs {
		if !oid(ref.ID, m.Format) || !strings.HasPrefix(ref.Name, "refs/") || strings.ContainsFunc(ref.Name, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return m, errors.New("workspace: invalid Git reference")
		}
		branch = branch || ref.Name == m.Branch && ref.ID == m.Head && strings.HasPrefix(m.Branch, "refs/heads/")
	}
	if !branch {
		return m, errors.New("workspace: HEAD branch identity mismatch")
	}
	seen, aliases := map[string]bool{}, map[string]string{}
	for _, f := range m.Files {
		if !validPath(f.Path) || seen[f.Path] || f.Size < 0 || f.Mode < 0 || f.Mode > 0o777 {
			return m, errors.New("workspace: invalid file descriptor")
		}
		if err := recordPortablePath(aliases, f.Path); err != nil {
			return m, err
		}
		seen[f.Path] = true
	}
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return m, errors.New("workspace: file/directory collision")
			}
		}
	}
	return m, nil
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
	m, err = source.each(func(m stored) error {
		_, err := g.run(ctx, repo, "init", "--quiet", "--template=", "--object-format="+m.Format)
		return err
	}, func(pack io.Reader) error {
		return g.stream(ctx, repo, pack, io.Discard, "index-pack", "--stdin", "--strict", "--threads=1")
	}, func(f workingFile, body io.Reader) error { return f.create(repo, body) })
	if err != nil {
		return Metadata{}, err
	}
	if err = publishGit(ctx, g, repo, m, maxBytes); err != nil {
		return Metadata{}, err
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return Metadata{}, errors.New("workspace: destination appeared during restore")
	}
	return m.metadata(), os.Rename(repo, target)
}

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

func (f workingFile) create(repo string, body io.Reader) error {
	name := filepath.Join(repo, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(f.Mode)|0o200)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Chmod(name, os.FileMode(f.Mode))
}

// publishGit checks the objects of a repository that has nothing else yet, and
// sets its references, HEAD and index.
func publishGit(ctx context.Context, g gitRunner, repo string, m stored, maxBytes int64) error {
	var tips, updates strings.Builder
	tips.WriteString(m.Head + "\n" + m.Index + "\n")
	for _, ref := range m.Refs {
		tips.WriteString(ref.ID + "\n")
		updates.WriteString("create " + ref.Name + " " + ref.ID + "\n")
	}
	if _, err := checkRepository(ctx, g, repo, m, []byte(tips.String()), maxBytes); err != nil {
		return err
	}
	if err := g.stream(ctx, repo, strings.NewReader(updates.String()), io.Discard, "update-ref", "--stdin"); err != nil {
		return err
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
	info := filepath.Join(repo, ".git", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "exclude"), []byte(m.Exclude), 0o600)
}
