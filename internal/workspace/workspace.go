// Package workspace saves a Git repository's history, its index and its working
// files, and publishes them again. Prepare only once every writer has stopped. No
// configuration, hook, credential or linked worktree is taken along. Publish makes a
// new directory and never merges into one that exists.
package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/andrewmccall/sproozi/internal/boundedio"
)

const sha1Format = "sha1"
const sha256Format = "sha256"
const gitFalse = "false"
const headRef = "HEAD"
const indexRef = "refs/sproozi-checkpoint/index"
const maxEntries = 10000
const scratchPrefix = "sproozi-workspace-"

// Metadata is the committed Git revision of a saved workspace.
type Metadata struct {
	Revision     string `json:"revision"`
	ObjectFormat string `json:"objectFormat"`
	SHA256       string `json:"sha256"`
}

type gitRunner struct {
	home     string
	limit    int64
	excludes string
}

// ErrByteLimit matches a capture or restore that exceeds its byte limit.
var ErrByteLimit = errors.New("workspace: byte limit exceeded")

// ErrUnbornRepository matches a repository with no commit yet.
var ErrUnbornRepository = errors.New("workspace: the repository has no commits")

// ErrNotRepository matches a capture root that is not the top-level directory
// of an ordinary Git repository.
var ErrNotRepository = errors.New("workspace: ordinary Git directory required")

func (g gitRunner) run(ctx context.Context, root string, args ...string) ([]byte, error) {
	out := &boundedio.Buffer{Max: g.limit}
	err := g.stream(ctx, root, nil, out, args...)
	if out.Exceeded() {
		// The output stopped at the limit, so Git may also have failed on the
		// closed pipe: the limit is the cause.
		return nil, fmt.Errorf("workspace: git %s output: %w", args[0], ErrByteLimit)
	}
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// stream runs Git with in as its input and out as its output.
func (g gitRunner) stream(ctx context.Context, root string, in io.Reader, out io.Writer, args ...string) error {
	base := make([]string, 0, 24+len(args))
	// Git must leave nothing running: its maintenance would change files that a
	// capture is reading.
	// It looks for no differences between large files, which takes long and memory.
	base = append(base, "-c", "core.bigFileThreshold=2m", "-c", "maintenance.auto=false", "-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.attributesFile="+os.DevNull, "-c", "core.autocrlf=false", "-c", "core.fileMode=true", "-c", "core.longpaths=true", "-c", "core.ignoreCase=false", "-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true")
	if g.excludes != "" {
		base = append(base, "-c", "core.excludesFile="+g.excludes)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = root
	cmd.Env = append(gitPlatformEnvironment(), "PATH="+os.Getenv("PATH"), "HOME="+g.home, "XDG_CONFIG_HOME="+g.home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0", "GIT_AUTHOR_NAME=Sproozi", "GIT_AUTHOR_EMAIL=checkpoint@invalid", "GIT_COMMITTER_NAME=Sproozi", "GIT_COMMITTER_EMAIL=checkpoint@invalid")
	stderr := &boundedio.Buffer{Max: 4096, Truncate: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("workspace: git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
func validPath(p string) bool {
	if p == "" || p == "." || len(p) > 4096 || path.IsAbs(p) || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00\r\n:<>\"|?*") {
		return false
	}
	for _, character := range p {
		if character < 32 {
			return false
		}
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || windowsReservedName(part) || strings.EqualFold(strings.TrimRight(part, ". "), ".git") || strings.EqualFold(part, ".gitmodules") {
			return false
		}
	}
	return true
}

func windowsReservedName(name string) bool {
	base := name
	extension := ""
	if i := strings.IndexByte(base, '.'); i >= 0 {
		extension = base[i+1:]
		base = base[:i]
	}
	// A short-name alias such as GIT~1 can address .git or another existing
	// long name on NTFS. Reject that spelling before restoring any file.
	if prefix, suffix, found := strings.Cut(base, "~"); found && prefix != "" && suffix != "" && len(base) <= 8 && len(extension) <= 3 {
		digits := true
		for _, character := range suffix {
			if character < '0' || character > '9' {
				digits = false
			}
		}
		if digits {
			return true
		}
	}
	switch strings.ToUpper(base) {
	case "CON", "CONIN$", "CONOUT$", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
		return true
	default:
		return false
	}
}

// recordPortablePath rejects names which address the same path on a
// case-insensitive Windows filesystem, including aliases in parent directories.
func recordPortablePath(seen map[string]string, name string) error {
	parts := strings.Split(name, "/")
	for i := range parts {
		actual := strings.Join(parts[:i+1], "/")
		key := strings.ToLower(actual)
		if previous, ok := seen[key]; ok && previous != actual {
			return fmt.Errorf("workspace: Windows path alias %q conflicts with %q", actual, previous)
		}
		seen[key] = actual
	}
	return nil
}
func oid(s, format string) bool {
	n := 40
	if format == sha256Format {
		n = 64
	}
	if len(s) != n {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == n/2 && strings.ToLower(s) == s
}

// sourceEntry inspects only selected paths and their parents. Excluded ignored
// sockets, symlinks and nested repositories are never traversed or transferred.
// The caller has stopped all writers, so validated parents cannot change during
// the subsequent read. Missing working paths represent tracked deletions. An
// entry refused for its own type or place is a *refusal.
func sourceEntry(root, relative string) (os.FileInfo, error) {
	base, err := os.Lstat(root)
	if err != nil || !base.IsDir() || base.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("workspace: root must be a real directory")
	}
	volume, reparse, err := inspectFilesystemPath(root, base)
	if err != nil || reparse {
		return nil, errors.New("workspace: root must be a real directory")
	}
	current := root
	parts := strings.Split(filepath.ToSlash(relative), "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		entryVolume, entryReparse, inspectErr := inspectFilesystemPath(current, info)
		if inspectErr != nil {
			return nil, inspectErr
		}
		last := i == len(parts)-1
		switch {
		case info.Mode()&os.ModeSymlink != 0 && last:
			return nil, &refusal{relative, reasonLink}
		case info.Mode()&os.ModeSymlink != 0:
			return nil, &refusal{relative, reasonBelowLink}
		case entryVolume != volume || entryReparse:
			return nil, &refusal{relative, reasonMount}
		case info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0:
			return nil, &refusal{relative, reasonPermissions}
		case !last && !info.IsDir() || !info.IsDir() && !info.Mode().IsRegular():
			return nil, &refusal{relative, reasonSpecial}
		}
		if info.IsDir() && current != filepath.Join(root, ".git") {
			if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil && last {
				return nil, &refusal{relative, reasonNested}
			} else if err == nil {
				return nil, &refusal{relative, reasonInNested}
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		if i == len(parts)-1 {
			return info, nil
		}
	}
	return nil, errors.New("workspace: empty source selection")
}

// mebibytes formats a byte count for an error message.
func mebibytes(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

func splitZero(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

// copyMetadata copies what Git needs of root's metadata to read the objects where
// they are.
func copyMetadata(root, repo string) error {
	gitRoot := filepath.Join(root, ".git")
	for _, name := range []string{"shallow", "commondir", "objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(gitRoot, name)); err == nil {
			return fmt.Errorf("workspace: unsupported Git layout: %s", name)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	count := 0
	for _, name := range []string{"objects", "refs", headRef, "index", "packed-refs"} {
		src := filepath.Join(gitRoot, name)
		if _, err := os.Lstat(src); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		if err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasSuffix(d.Name(), ".promisor") {
				return errors.New("workspace: partial repositories unsupported")
			}
			if count++; count > maxEntries {
				return errors.New("workspace: too many Git metadata entries")
			}
			rel, err := filepath.Rel(gitRoot, p)
			if err != nil {
				return err
			}
			if info, err := sourceEntry(root, filepath.Join(".git", rel)); err != nil || info == nil {
				return fmt.Errorf("workspace: selected Git metadata unavailable: %w", err)
			}
			dst := filepath.Join(repo, ".git", rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o700)
			}
			if name == "objects" {
				return nil
			}
			from, err := os.Open(p)
			if err != nil {
				return err
			}
			defer func() { _ = from.Close() }()
			to, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(to, from)
			return errors.Join(err, to.Close())
		}); err != nil {
			return err
		}
	}
	shared, err := filepath.Glob(filepath.Join(gitRoot, "sharedindex.*"))
	if err == nil && len(shared) > 0 {
		err = errors.New("workspace: split index unsupported")
	}
	return err
}

func checkTree(ctx context.Context, g gitRunner, repo, tree string) error {
	out, err := g.run(ctx, repo, "ls-tree", "-rz", tree)
	if err != nil {
		return err
	}
	seen := map[string]string{}
	for _, item := range splitZero(out) {
		parts := strings.SplitN(item, "\t", 2)
		if len(parts) != 2 {
			return errors.New("workspace: invalid tree")
		}
		fields := strings.Fields(parts[0])
		if len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") || !validPath(parts[1]) {
			return errors.New("workspace: unsupported tree path or mode")
		}
		if err = recordPortablePath(seen, parts[1]); err != nil {
			return err
		}
	}
	return nil
}
func checkIndexLayout(run func(...string) ([]byte, error)) error {
	conflict, err := run("ls-files", "--unmerged", "-z")
	if err != nil {
		return err
	}
	if len(conflict) > 0 {
		return errors.New("workspace: conflicted index unsupported")
	}
	flags, err := run("ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for _, line := range splitZero(flags) {
		if len(line) > 0 && (line[0] == 'S' || line[0] >= 'a' && line[0] <= 'z') {
			return errors.New("workspace: sparse or assume-unchanged index unsupported")
		}
	}
	if _, err = run("show-ref", "--verify", indexRef); err == nil {
		return errors.New("workspace: reserved checkpoint ref already exists")
	}
	return nil
}

// selectWorkingFiles lists the files a capture takes from the working tree, by
// path, as they are now. It fails on an entry that it refuses, or, when omitted is
// not nil, leaves it out and records it there.
func selectWorkingFiles(run func(...string) ([]byte, error), root string, selectedIgnored []string,
	omitted *Omissions) ([]workingFile, error) {
	names, err := run("ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	selected := map[string]bool{}
	for _, name := range splitZero(names) {
		selected[name] = true
	}
	indexModes, err := capturedIndexModes(run)
	if err != nil {
		return nil, err
	}
	lost := map[string]bool{}
	for _, name := range selectedIgnored {
		if !validPath(name) {
			return nil, fmt.Errorf("workspace: invalid ignored path %q", name)
		}
		ignored, err := run("ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", name)
		if err != nil {
			return nil, err
		}
		match := false
		for _, p := range splitZero(ignored) {
			if p == name {
				match = true
			}
		}
		if !match {
			if omitted != nil {
				// A stop keeps a selection that is no longer ignored as any
				// other working file, and leaves anything else out.
				if !selected[name] {
					selected[name], lost[name] = true, true
				}
				continue
			}
			info, statErr := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
			switch {
			case os.IsNotExist(statErr):
				return nil, fmt.Errorf("workspace: ignored file %s does not exist in the repository", name)
			case statErr == nil && info.Mode().IsRegular():
				return nil, fmt.Errorf("workspace: %s is not ignored by Git, so it is copied already; "+
					"leave it out of --include-ignored", name)
			}
			return nil, fmt.Errorf("workspace: selection is not an ignored regular file: %s", name)
		}
		selected[name] = true
	}
	ordered := make([]string, 0, len(selected))
	if len(selected) > maxEntries {
		return nil, errors.New("workspace: too many selected entries")
	}
	for name := range selected {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	// The index's paths are portable (checkTree), so of an untracked path
	// and an index path that alias each other, the untracked one is refused.
	aliases := map[string]string{}
	for name := range indexModes {
		if err = recordPortablePath(aliases, name); err != nil {
			return nil, err
		}
	}
	files := make([]workingFile, 0, len(ordered))
	for _, name := range ordered {
		var info os.FileInfo
		if lost[name] {
			err = &refusal{name, reasonSelection}
		} else {
			info, err = workingEntry(root, name, aliases, indexModes)
		}
		if err = omitted.leaveOut(err); err != nil {
			return nil, err
		}
		if info == nil {
			continue
		}
		indexMode, tracked := indexModes[name]
		files = append(files, workingFile{Path: name, Size: info.Size(),
			Mode: capturedFileMode(info, indexMode, tracked), written: info.ModTime()})
	}
	return files, nil
}

// workingEntry checks one name Git listed for capture. It is nil, with no
// error, for a tracked file deleted from the working tree. An accepted
// untracked name is recorded in aliases. Git lists an untracked nested
// repository as its directory with a trailing slash.
func workingEntry(root, name string, aliases map[string]string, indexModes map[string]int64) (os.FileInfo, error) {
	if directory, ok := strings.CutSuffix(name, "/"); ok && validPath(directory) {
		if _, err := sourceEntry(root, directory); err != nil {
			return nil, err
		}
		return nil, &refusal{directory, reasonSpecial}
	}
	if !validPath(name) {
		return nil, &refusal{name, reasonName}
	}
	info, err := sourceEntry(root, name)
	if err != nil || info == nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &refusal{name, reasonSpecial}
	}
	if _, tracked := indexModes[name]; !tracked {
		if err = recordPortablePath(aliases, name); err != nil {
			return nil, &refusal{name, reasonAlias}
		}
	}
	return info, nil
}

func capturedIndexModes(run func(...string) ([]byte, error)) (map[string]int64, error) {
	out, err := run("ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	modes := make(map[string]int64)
	for _, item := range splitZero(out) {
		meta, name, ok := strings.Cut(item, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[2] != "0" || (fields[0] != "100644" && fields[0] != "100755") {
			return nil, errors.New("workspace: unsupported index path or mode")
		}
		mode, parseErr := strconv.ParseInt(fields[0], 8, 64)
		if parseErr != nil {
			return nil, errors.New("workspace: invalid index mode")
		}
		modes[name] = mode
	}
	return modes, nil
}
