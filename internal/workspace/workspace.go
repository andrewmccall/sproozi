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
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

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
	base = append(base, "-c", "core.bigFileThreshold="+strconv.Itoa(bigFile), "-c", "maintenance.auto=false", "-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.attributesFile="+os.DevNull, "-c", "core.autocrlf=false", "-c", "core.fileMode=true", "-c", "core.longpaths=true", "-c", "core.ignoreCase=false", "-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true")
	if g.excludes != "" {
		base = append(base, "-c", "core.excludesFile="+g.excludes)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = root
	cmd.Env = append(gitPlatformEnvironment(), "PATH="+os.Getenv("PATH"), "HOME="+g.home, "XDG_CONFIG_HOME="+g.home, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0", "GIT_AUTHOR_NAME=Sproozi", "GIT_AUTHOR_EMAIL=checkpoint@invalid", "GIT_COMMITTER_NAME=Sproozi", "GIT_COMMITTER_EMAIL=checkpoint@invalid")
	// A process that Git left behind must not hold its output open.
	cmd.WaitDelay = 5 * time.Second
	stderr := &boundedio.Buffer{Max: 4096, Truncate: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("workspace: git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// bigFile is the size from which Git stores a file's content whole.
const bigFile = 2 << 20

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
		if part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || windowsReservedName(part) || strings.EqualFold(strings.TrimRight(part, ". "), gitDir) || strings.EqualFold(part, ".gitmodules") {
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
		key := strings.ToLower(encodeName(actual))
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

// entry inspects only selected paths and their parents. Excluded ignored
// sockets, symlinks and nested repositories are never traversed or transferred.
// The caller has stopped all writers, so validated parents cannot change during
// the subsequent read. Missing working paths represent tracked deletions. An
// entry refused for its own type or place is a *refusal.
func (t tree) entry(relative string) (os.FileInfo, error) {
	root := t.root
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
		info, err := t.lstat(current)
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
		if info.IsDir() && current != filepath.Join(root, gitDir) {
			if _, err := os.Lstat(filepath.Join(current, gitDir)); err == nil && last {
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

const (
	// maxMetadata is what is copied of it, which must fit in the checkpoint helper's
	// temporary directory. The objects stay where they are.
	maxMetadata = 12 << 20
	// maxMetadataEntries is far more than the loose objects that Git leaves before it
	// packs them.
	maxMetadataEntries = 200000
)

// copyMetadata copies what Git needs of the tree's metadata to read the objects where
// they are.
func (t tree) copyMetadata(ctx context.Context, repo string) error {
	gitRoot := filepath.Join(t.root, gitDir)
	for _, name := range []string{"shallow", "commondir", "objects/info/alternates", "objects/info/http-alternates"} {
		if _, err := os.Lstat(filepath.Join(gitRoot, name)); err == nil {
			return fmt.Errorf("workspace: unsupported Git layout: %s", name)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	count, room := 0, int64(maxMetadata)
	for _, name := range []string{"objects", "refs", headRef, "packed-refs", "index"} {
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
			if err = ctx.Err(); err != nil {
				return err
			}
			if count++; count > maxMetadataEntries {
				return errors.New("workspace: too many Git metadata entries")
			}
			rel, err := filepath.Rel(gitRoot, p)
			if err != nil {
				return err
			}
			info, err := t.entry(filepath.Join(gitDir, rel))
			if err != nil || info == nil {
				return fmt.Errorf("workspace: selected Git metadata unavailable: %w", err)
			}
			dst := filepath.Join(repo, gitDir, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o700)
			}
			if name == "objects" {
				return nil
			}
			// The index is last, so that one which is too large costs no more than what
			// was staged.
			if info.Size() > room {
				return fmt.Errorf("workspace: Git's %s is too large: %s", name, mebibytes(info.Size()))
			}
			room -= info.Size()
			from, _, err := t.open(p)
			if err != nil {
				return err
			}
			defer func() { _ = from.Close() }()
			to, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(to, io.LimitReader(from, info.Size()))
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

// checkTree checks the paths and kinds of a tree that Git will write out. Of a person's
// own repository (own) every one must be a file that each platform can hold, as a
// session's agent works with all of them. What an agent committed is kept as it is:
// nothing but the files that fileRules accept is ever written out, and Git itself
// refuses, here and wherever it is restored, a path that could reach its own directory
// (read-tree, and fsck in checkRepository).
func checkTree(ctx context.Context, g gitRunner, repo, tree string, own bool) error {
	out, err := g.run(ctx, repo, "ls-tree", "-rz", tree)
	if err != nil {
		return err
	}
	seen := map[string]string{}
	for _, item := range splitZero(out) {
		if err = ctx.Err(); err != nil {
			return err
		}
		parts := strings.SplitN(item, "\t", 2)
		if len(parts) != 2 {
			return errors.New("workspace: invalid tree")
		}
		fields := strings.Fields(parts[0])
		if len(fields) != 3 || !slices.Contains([]string{modeFile, modeExecutable, modeLink, modeModule}, fields[0]) || !treePath(parts[1]) {
			return errors.New("workspace: unsupported tree path or mode")
		}
		if !own {
			continue
		}
		switch {
		case fields[0] == modeModule:
			return fmt.Errorf("workspace: %q is a submodule, which this workspace can't hold", parts[1])
		case fields[0] == modeLink:
			return fmt.Errorf("workspace: %q is a symbolic link, which this workspace can't hold", parts[1])
		case !validPath(parts[1]):
			return fmt.Errorf("workspace: %q is a name that can't be restored on every platform", parts[1])
		}
		if err = recordPortablePath(seen, parts[1]); err != nil {
			return err
		}
	}
	return nil
}

// treePath reports a path that Git can write out in a tree: any bytes, as Git takes them,
// but no part that is empty, "." or "..".
func treePath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// The kinds of entry that a tree can have, as Git writes them.
const (
	modeFile       = "100644"
	modeExecutable = "100755"
	modeLink       = "120000"
	modeModule     = "160000"
)

// unsupported is a repository that no try can save, and why.
type unsupported struct{ reason string }

func (u *unsupported) Error() string { return "workspace: unsupported repository: " + u.reason }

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
			return &unsupported{"its index is sparse, or marks files as unchanged"}
		}
	}
	if _, err = run("show-ref", "--verify", indexRef); err == nil {
		return &unsupported{"it holds the reserved reference " + indexRef}
	}
	return nil
}

// workingFile is the entry name of the working tree, which a stop that leaves out
// (leaving) can read, or a *refusal.
func (t tree) workingFile(ctx context.Context, name string, take Selection, leaving bool, aliases map[string]string,
	indexModes map[string]string) (os.FileInfo, error) {
	info, err := t.workingEntry(name, aliases, indexModes)
	if !leaving {
		return info, err
	}
	if err == nil && info != nil {
		err = t.readable(ctx, filepath.Join(t.root, filepath.FromSlash(name)), len(take.Skip) > 0)
	}
	if _, refused := errors.AsType[*refusal](err); err == nil || refused {
		return info, err
	}
	switch {
	case ctx.Err() != nil:
		return info, &refusal{name, reasonNoTime}
	case take.Beforehand && errors.Is(err, fs.ErrPermission):
		// The save makes it readable, as its owner.
		return info, nil
	default:
		return info, &refusal{name, reasonUnreadable}
	}
}

// selectWorkingFiles lists the files a capture takes from the working tree, by
// path, as they are now. It fails on an entry that it refuses, or, when omitted is
// not nil, leaves it out and records it there, also one of more than room bytes or one
// that it has no time for.
func (t tree) selectWorkingFiles(ctx context.Context, run func(...string) ([]byte, error), take Selection, omitted *Omissions,
	tracked map[string]bool, room int64) ([]workingFile, error) {
	names, err := run("ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if errors.Is(err, ErrByteLimit) && omitted != nil {
		// Every try would list as many; the tracked files are fewer.
		if names, err = run("ls-files", "--cached", "-z"); err == nil {
			err = omitted.leaveOut(&refusal{".", reasonUnlisted})
		}
	}
	if err != nil {
		return nil, err
	}
	selected := maps.Clone(tracked)
	if selected == nil {
		selected = map[string]bool{}
	}
	for _, name := range splitZero(names) {
		selected[name] = true
	}
	indexModes, err := capturedIndexModes(run)
	if err != nil {
		return nil, err
	}
	lost, err := selectIgnored(run, t.root, take.Ignored, selected, omitted != nil)
	if err != nil {
		return nil, err
	}
	ordered := make([]string, 0, len(selected))
	for name := range selected {
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	// A person's own workspace can't have two paths that differ only in case.
	var aliases map[string]string
	var changed map[string]bool
	if omitted == nil {
		aliases = map[string]string{}
		for name := range indexModes {
			if err = recordPortablePath(aliases, name); err != nil {
				return nil, err
			}
		}
	} else if changed, err = changedLinks(run, indexModes); err != nil {
		return nil, err
	}
	files, rules := make([]workingFile, 0, min(len(ordered), maxEntries)), newFileRules()
	for _, name := range ordered {
		var info os.FileInfo
		switch {
		case ctx.Err() != nil && omitted == nil:
			return nil, ctx.Err()
		case ctx.Err() != nil:
			err = &refusal{name, reasonNoTime}
		case lost[name]:
			err = &refusal{name, reasonSelection}
		case slices.Contains(take.Skip, name):
			err = &refusal{name, reasonChanged}
		default:
			info, err = t.workingFile(ctx, name, take, omitted != nil, aliases, indexModes)
			if r, ok := errors.AsType[*refusal](err); ok && r.reason == reasonLink && indexModes[name] == modeLink && !changed[name] {
				r.reason = reasonLinkKept
			}
		}
		if err != nil {
			if err = omitted.leaveOut(err); err != nil {
				return nil, err
			}
			continue
		}
		if info == nil {
			continue
		}
		f := workingFile{Path: name, Size: info.Size(), Mode: capturedFileMode(info, indexModes[name] == modeExecutable),
			written: info.ModTime()}
		if err = rules.accept(f, room); err == nil {
			files = append(files, f)
		} else if err = omitted.leaveOut(err); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// selectIgnored adds the ignored files that a person named to selected, and returns
// those that a stopped visit no longer has.
func selectIgnored(run func(...string) ([]byte, error), root string, names []string, selected map[string]bool,
	stopped bool) (map[string]bool, error) {
	lost := map[string]bool{}
	for _, name := range names {
		if !validPath(name) {
			return lost, fmt.Errorf("workspace: invalid ignored path %q", name)
		}
		ignored, err := run("ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", name)
		if err != nil {
			return lost, err
		}
		match := false
		for _, p := range splitZero(ignored) {
			if p == name {
				match = true
			}
		}
		if !match {
			if stopped {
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
				return lost, fmt.Errorf("workspace: ignored file %s does not exist in the repository", name)
			case statErr == nil && info.Mode().IsRegular():
				return lost, fmt.Errorf("workspace: %s is not ignored by Git, so it is copied already; "+
					"leave it out of --include-ignored", name)
			}
			return lost, fmt.Errorf("workspace: selection is not an ignored regular file: %s", name)
		}
		selected[name] = true
	}
	return lost, nil
}

// workingEntry checks one name Git listed for capture. It is nil, with no
// error, for a tracked file deleted from the working tree. An accepted
// untracked name is recorded in aliases, unless that is nil. Git lists an untracked nested
// repository as its directory with a trailing slash.
func (t tree) workingEntry(name string, aliases, indexModes map[string]string) (os.FileInfo, error) {
	if directory, ok := strings.CutSuffix(name, "/"); ok && validPath(directory) {
		if _, err := t.entry(directory); err != nil {
			return nil, err
		}
		return nil, &refusal{directory, reasonSpecial}
	}
	info, err := t.entry(name)
	if err == nil && info != nil && !validPath(name) {
		err = &refusal{name, reasonName}
	}
	if err != nil || info == nil {
		return nil, err
	}
	if info.IsDir() && indexModes[name] == modeModule {
		// A submodule that was never checked out is an empty directory.
		return nil, nil
	}
	if !info.Mode().IsRegular() {
		return nil, &refusal{name, reasonSpecial}
	}
	if _, tracked := indexModes[name]; !tracked && aliases != nil {
		if err = recordPortablePath(aliases, name); err != nil {
			return nil, &refusal{name, reasonAlias}
		}
	}
	return info, nil
}

// changedLinks are the links whose target is not the one that the index holds.
func changedLinks(run func(...string) ([]byte, error), indexModes map[string]string) (map[string]bool, error) {
	var links []string
	for name, mode := range indexModes {
		if mode == modeLink && len(links) < maxOmittedListed*50 {
			links = append(links, name)
		}
	}
	if len(links) == 0 {
		return nil, nil
	}
	out, err := run(append([]string{"--literal-pathspecs", "diff-files", "--name-only", "--ignore-submodules=all", "-z", "--"}, links...)...)
	changed := map[string]bool{}
	for _, name := range splitZero(out) {
		changed[name] = true
	}
	return changed, err
}

func capturedIndexModes(run func(...string) ([]byte, error)) (map[string]string, error) {
	out, err := run("ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	modes := make(map[string]string)
	for _, item := range splitZero(out) {
		meta, name, ok := strings.Cut(item, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[2] != "0" {
			return nil, errors.New("workspace: unsupported index path or mode")
		}
		modes[name] = fields[0]
	}
	return modes, nil
}

const (
	// gitDir is the name of Git's directory in a working tree.
	gitDir = ".git"
	// quietFlag makes a Git command print only what it was asked for.
	quietFlag = "--quiet"
)
