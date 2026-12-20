package workspace

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/boundedio"
	"github.com/andrewmccall/sproozi/internal/privatefs"
)

// The parts of a stored workspace, in the order they are written: what it holds,
// its Git objects as one pack, and its working files by number.
const (
	manifestPart = "manifest.json"
	packPart     = "repository.pack"
)

func filePart(i int) string { return fmt.Sprintf("files/%08d", i) }

const (
	storedVersion = 2
	// maxListing bounds what Git lists and what the manifest holds.
	maxListing = 64 << 20
	maxExclude = 1 << 20
	maxRefs    = 100000
	// defaultPackMemory is how large a pack may be to be kept while it is measured,
	// rather than made again when it is written.
	defaultPackMemory = 16 << 20
)

// packMemory is defaultPackMemory; tests replace it.
var packMemory int64 = defaultPackMemory

// workingFile is one file of the working tree.
type workingFile struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mode    int64  `json:"mode"`
	written time.Time
}

type storedRef struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

// stored is the manifest of a stored workspace. Its sizes are those of the parts
// that follow it. The whole archive has one digest, so the parts have none.
type stored struct {
	Version int           `json:"version"`
	Head    string        `json:"head"`
	Branch  string        `json:"branch,omitempty"`
	Index   string        `json:"index"`
	Format  string        `json:"format"`
	Exclude string        `json:"exclude,omitempty"`
	Refs    []storedRef   `json:"refs,omitempty"`
	Pack    int64         `json:"pack"`
	Files   []workingFile `json:"files,omitempty"`
}

// Sink takes the parts of a stored workspace in order. size is exact.
type Sink func(name string, size int64, body io.Reader) error

// Source gives them back in order, and io.EOF after the last.
type Source func() (name string, size int64, body io.Reader, err error)

// Selection says what a Prepare takes.
type Selection struct {
	// Ignored names the ignored files to take along.
	Ignored []string
	// Stopped is for a visit's workspace once its writers are fenced: an entry
	// that is refused for its own content is left out and listed, instead of
	// failing the capture.
	Stopped bool
	// WithoutHistory leaves Git's history of a stopped visit out, as an earlier try
	// did not live through it.
	WithoutHistory bool
	// WithoutFiles leaves out the files too: the rest of a visit is saved without its
	// workspace.
	WithoutFiles bool
	// Beforehand is for a workspace that is still worked in: what Git's history keeps of
	// the entries left out isn't listed.
	Beforehand bool
	excludes   string
}

// Snapshot is a checked workspace whose size is known. Its Git objects and files
// are read when it is written, so nothing may change them in between.
type Snapshot struct {
	manifest stored
	listing  []byte
	omitted  Omissions
	root     string
	git      gitRunner
	scratch  string
	// repo is the scratch repository that reads root's objects. objects is how many
	// of them are saved.
	repo    string
	objects int64
	// without: an earlier try did not live through reading the history.
	without bool
	// own: a person's own repository, not a stopped visit's.
	own  bool
	tips []byte
	pack []byte
	// contents are the files of one that was read from memory.
	contents [][]byte
	// made is a repository that only this snapshot uses.
	made string
}

// Close removes what Prepare made.
func (s *Snapshot) Close() {
	for _, dir := range []string{s.scratch, s.made} {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
}

// Size is how many bytes WriteTo writes.
func (s *Snapshot) Size() int64 {
	total := int64(len(s.listing)) + s.manifest.Pack
	for _, f := range s.manifest.Files {
		total += f.Size
	}
	return total
}

// Needs is how many bytes a restore writes: also the indexes that Git makes of the
// pack and of the files, with a little for the rest of an empty repository.
func (s *Snapshot) Needs() int64 {
	total := s.Size() + emptyRepository + s.objects*packIndexRow
	for _, f := range s.manifest.Files {
		total += fileIndexRow + int64(len(f.Path))
	}
	return total
}

const (
	// emptyRepository counts its directories too.
	emptyRepository = 128 << 10
	// packIndexRow is an object's row in the index of a pack and in its reverse
	// index, with the longest object name.
	packIndexRow = 48
	// fileIndexRow is a file's row in Git's index, without its path.
	fileIndexRow = 84
)

// Metadata is the snapshot's committed revision.
func (s *Snapshot) Metadata() Metadata { return s.manifest.metadata() }

// Omitted is what a stopped visit's snapshot left out.
func (s *Snapshot) Omitted() Omissions { return s.omitted }

func (m stored) metadata() Metadata { return Metadata{Revision: m.Head, ObjectFormat: m.Format} }

// PrepareLocal is Prepare for a workspace on the user's own machine, with the
// excludes file that the user's Git applies.
func PrepareLocal(ctx context.Context, root string, ignored []string, maxBytes int64) (*Snapshot, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	excludes, err := userExcludesFile(ctx, root)
	if err != nil {
		return nil, err
	}
	return Prepare(ctx, root, Selection{Ignored: ignored, excludes: excludes}, maxBytes)
}

// Prepare checks the workspace at root and measures what it would save. It
// changes nothing there and copies no Git objects. Unborn, conflicted,
// shallow, partial, sparse, split-index, submodule and linked-worktree
// repositories are unsupported. What it saves may have at most maxBytes.
func Prepare(ctx context.Context, root string, take Selection, maxBytes int64) (_ *Snapshot, err error) {
	if err = ValidateIgnoredPaths(take.Ignored); err != nil {
		return nil, err
	}
	if root, err = filepath.Abs(root); err != nil {
		return nil, err
	}
	s := &Snapshot{root: root, without: take.WithoutHistory, own: !take.Stopped}
	if s.scratch, err = privatefs.TempDir("", scratchPrefix+"capture-"); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	s.git = gitRunner{home: s.scratch, limit: maxListing, excludes: take.excludes}
	s.omitted.onlyLost = take.Beforehand
	var omitted *Omissions
	if take.Stopped {
		omitted = &s.omitted
		if info, statErr := os.Stat(root); take.WithoutFiles || os.IsNotExist(statErr) || statErr == nil && !info.IsDir() {
			return s, s.withoutFiles(ctx, maxBytes)
		}
		err = s.stoppedGit(ctx, maxBytes)
		s.nameWorktrees()
	} else if err = s.link(ctx); err == nil {
		err = s.readGit(ctx, maxBytes)
	}
	if err != nil {
		return nil, err
	}
	run := func(a ...string) ([]byte, error) { return s.run(ctx, a...) }
	look, cancel := Share(ctx, 2)
	defer cancel()
	if s.manifest.Files, err = selectWorkingFiles(look, run, root, take.Ignored, omitted, maxBytes); err != nil {
		return nil, err
	}
	s.manifest.Exclude, err = readExclude(root)
	if err = omitted.leaveOut(err); err != nil {
		return nil, err
	}
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return nil, err
	}
	if take.Stopped {
		s.leaveOutLargest(maxBytes)
	} else if needs := s.Needs(); needs > maxBytes {
		return nil, fmt.Errorf("%w: the working files take %s of %s", ErrByteLimit, mebibytes(needs), mebibytes(maxBytes))
	} else if err = s.measurePack(ctx, maxBytes-needs); err != nil {
		return nil, err
	}
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return nil, err
	}
	// A restore reads it by the same rules.
	if _, err = parseManifest(s.listing); err != nil {
		return nil, err
	}
	if needs := s.Needs(); needs > maxBytes {
		return nil, fmt.Errorf("%w: it takes %s of %s", ErrByteLimit, mebibytes(needs), mebibytes(maxBytes))
	}
	return s, nil
}

// leaveOutLargest leaves out and lists the largest files until the rest fits in
// maxBytes. Files that really are on a volume of that size fit, so it only acts on
// one that claims more than it holds, or when the limit is smaller than the volume.
func (s *Snapshot) leaveOutLargest(maxBytes int64) {
	over := s.Needs() - maxBytes
	if over <= 0 {
		return
	}
	bySize := slices.Clone(s.manifest.Files)
	slices.SortStableFunc(bySize, func(a, b workingFile) int { return cmp.Compare(b.Size, a.Size) })
	out := map[string]bool{}
	for _, f := range bySize {
		if over <= 0 {
			break
		}
		over -= f.Size
		out[f.Path] = true
		s.omitted.first(f.Path, fmt.Sprintf("%s, %s", reasonTooLarge, mebibytes(f.Size)))
	}
	s.manifest.Files = slices.DeleteFunc(s.manifest.Files, func(f workingFile) bool { return out[f.Path] })
}

func (s *Snapshot) run(ctx context.Context, a ...string) ([]byte, error) {
	return s.git.run(ctx, s.scratch,
		append([]string{"--git-dir=" + filepath.Join(s.repo, ".git"), "--work-tree=" + s.root}, a...)...)
}

// stoppedGit reads and measures the history of a stopped visit's workspace. When
// that can't be saved, or can't be checked in its share of the time, it is replaced
// by one empty commit: losing it must not cost the files, and nobody can repair it
// any more.
func (s *Snapshot) stoppedGit(ctx context.Context, maxBytes int64) error {
	// The rest of the time is for the files and the chats.
	within, cancel := Share(ctx, 2)
	if s.without {
		within, cancel = context.WithTimeout(ctx, 0)
	}
	defer cancel()
	history := func() error {
		s.manifest.Refs = nil
		if err := s.readGit(within, maxBytes); err != nil {
			return err
		}
		start := time.Now()
		if err := s.measurePack(within, maxBytes-s.Needs()); err != nil {
			return err
		}
		// The pack is made once more when it is written.
		if until, ok := within.Deadline(); ok && time.Until(until) < time.Since(start) {
			return errSlowHistory
		}
		return nil
	}
	err := s.link(within)
	if err == nil {
		err = history()
	}
	if err != nil && within.Err() == nil && refusesHistory(err) && !errors.Is(err, ErrByteLimit) &&
		!errors.Is(err, ErrNotRepository) && !errors.Is(err, errSlowHistory) {
		// The index can be all that is wrong, as in an unfinished merge.
		if s.indexFromHead(within) == nil {
			if err = history(); err == nil && !s.unfinished() {
				s.omitted.first(".git/index", reasonIndex)
			}
		}
	}
	if err == nil {
		s.nameUnfinished()
	}
	if err == nil || ctx.Err() != nil || within.Err() == nil && !refusesHistory(err) {
		return err
	}
	why := "it is damaged or of an unsupported kind"
	switch {
	case within.Err() != nil, errors.Is(err, errSlowHistory):
		why = "checking it took too long"
	case errors.Is(err, ErrByteLimit):
		why = "it is too large"
	case errors.Is(err, ErrNotRepository):
		why = "there is none"
	case errors.Is(err, ErrUnbornRepository):
		why = "its branch has no commit"
	}
	s.omitted = Omissions{onlyLost: s.omitted.onlyLost}
	s.omitted.first(".git", reasonHistory+why)
	if err = os.RemoveAll(filepath.Join(s.scratch, "repo")); err != nil {
		return err
	}
	if err = s.emptyGit(ctx); err != nil {
		return err
	}
	if err = s.readGit(ctx, maxBytes); err != nil {
		return err
	}
	return s.measurePack(ctx, maxBytes-s.Needs())
}

// indexFromHead makes the scratch repository again, with HEAD's files as its index.
func (s *Snapshot) indexFromHead(ctx context.Context) error {
	// What was written of the index goes too, as Git checks every object that is there.
	if err := os.RemoveAll(filepath.Join(s.scratch, "repo")); err != nil {
		return err
	}
	if err := s.link(ctx); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.repo, ".git", "index")); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err := s.run(ctx, "read-tree", headRef)
	return err
}

// nameUnfinished lists what a saved history doesn't keep of Git's own state.
func (s *Snapshot) nameUnfinished() {
	if s.unfinished() {
		s.omitted.first(".git", reasonUnfinished)
	}
	// A log that is larger holds many.
	const stashes, maxStashLog = ".git/logs/refs/stash", 1 << 20
	if log, err := readSmall(s.root, stashes, maxStashLog, reasonStash); err != nil || strings.Count(log, "\n") > 1 {
		s.omitted.first(stashes, reasonStash)
	}
}

// nameWorktrees lists the repository's other worktrees, such as the one that Codex makes
// for a new chat when asked to: their directories are no part of this one. What is on a
// branch is in the history.
func (s *Snapshot) nameWorktrees() {
	const trees = ".git/worktrees"
	dir, err := os.Open(filepath.Join(s.root, filepath.FromSlash(trees)))
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()
	names, _ := dir.Readdirnames(maxWorktrees)
	slices.Sort(names)
	for _, name := range names {
		at, err := readSmall(s.root, trees+"/"+name+"/gitdir", maxExclude, reasonSpecial)
		if err != nil || at == "" {
			continue
		}
		if tree := filepath.Dir(strings.TrimSpace(at)); exists(tree) {
			s.omitted.first(tree, reasonWorktree)
		}
	}
}

// maxWorktrees is how many other worktrees are looked at.
const maxWorktrees = 1000

func exists(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

// unfinished reports that Git was in the middle of an operation over several commits.
func (s *Snapshot) unfinished() bool {
	return slices.ContainsFunc([]string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "BISECT_LOG", "sequencer"},
		func(name string) bool { return exists(filepath.Join(s.root, ".git", name)) })
}

// withoutFiles makes the snapshot of a workspace whose files can't be saved, so that a
// visit's chats are.
func (s *Snapshot) withoutFiles(ctx context.Context, maxBytes int64) error {
	if err := s.emptyGit(ctx); err != nil {
		return err
	}
	s.omitted = Omissions{onlyLost: s.omitted.onlyLost}
	s.omitted.first(".", reasonNoFiles)
	if err := s.readGit(ctx, maxBytes); err != nil {
		return err
	}
	s.manifest.Files = []workingFile{}
	var err error
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return err
	}
	if err = s.measurePack(ctx, maxBytes-s.Needs()); err != nil {
		return err
	}
	s.listing, err = marshalManifest(s.manifest)
	return err
}

var errSlowHistory = errors.New("workspace: Git's history takes too long to write")

// Share is the part of ctx's time that is left for work after which other work must
// still be done: half of it, or less when it is cut into more parts. Without a
// deadline it is ctx.
func Share(ctx context.Context, parts time.Duration) (context.Context, context.CancelFunc) {
	until, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Until(until)/parts)
}

// refusesHistory reports an error of the repository itself, which a retry would find
// again, rather than of this machine.
func refusesHistory(err error) bool {
	var exit *exec.ExitError
	var start *exec.Error
	switch {
	case errors.As(err, &exit):
		return exit.ExitCode() > 0 && !slices.ContainsFunc([]string{"Input/output error", "Too many open files"},
			func(cause string) bool { return strings.Contains(err.Error(), cause) })
	case errors.As(err, &start), isMachineError(err):
		return false
	}
	return true
}

// emptyGit makes the scratch repository one with an empty commit.
func (s *Snapshot) emptyGit(ctx context.Context) error {
	s.repo = filepath.Join(s.scratch, "empty")
	s.manifest, s.pack, s.objects = stored{Version: storedVersion, Format: sha1Format}, nil, 0
	if err := os.Mkdir(s.repo, 0o700); err != nil {
		return err
	}
	for _, a := range [][]string{{"init", "--quiet", "--template=", "--object-format=" + sha1Format, "--initial-branch=main"},
		{"commit", "--quiet", "--allow-empty", "--message", "Files saved by Sproozi without their Git history"}} {
		if _, err := s.git.run(ctx, s.repo, a...); err != nil {
			return err
		}
	}
	return nil
}

// link makes the scratch repository one with root's references and index, which
// reads Git's objects where they are.
func (s *Snapshot) link(ctx context.Context) error {
	if info, err := sourceEntry(s.root, ".git"); err != nil || info == nil || !info.IsDir() {
		return ErrNotRepository
	}
	s.repo = filepath.Join(s.scratch, "repo")
	repo := s.repo
	// Only this value of the source configuration is read, and no command runs
	// with it.
	if _, err := sourceEntry(s.root, ".git/config"); err != nil {
		return err
	}
	format := sha1Format
	if configured, err := s.git.run(ctx, s.scratch, "config", "--no-includes", "--file",
		filepath.Join(s.root, ".git", "config"), "--get", "extensions.objectFormat"); err == nil {
		format = strings.TrimSpace(string(configured))
	}
	if format != sha1Format && format != sha256Format {
		return errors.New("workspace: unsupported Git object format")
	}
	s.manifest = stored{Version: storedVersion, Format: format}
	if err := os.Mkdir(repo, 0o700); err != nil {
		return err
	}
	if _, err := s.git.run(ctx, repo, "init", "--quiet", "--template=", "--object-format="+format); err != nil {
		return err
	}
	objects := filepath.ToSlash(filepath.Join(s.root, ".git", "objects"))
	if strings.ContainsAny(objects, "\r\n") {
		return errors.New("workspace: the repository's path contains a line break")
	}
	info := filepath.Join(repo, ".git", "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	return copyMetadata(ctx, s.root, repo)
}

// readGit reads and checks the references, the index and every object they need.
func (s *Snapshot) readGit(ctx context.Context, maxBytes int64) error {
	run := func(a ...string) ([]byte, error) { return s.run(ctx, a...) }
	head, err := run("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return ErrUnbornRepository
	}
	branch, _ := run("symbolic-ref", "--quiet", "HEAD")
	if err = checkIndexLayout(run); err != nil {
		return err
	}
	tree, err := run("write-tree")
	if err != nil {
		return err
	}
	m := &s.manifest
	m.Head, m.Branch, m.Index = strings.TrimSpace(string(head)), strings.TrimSpace(string(branch)), strings.TrimSpace(string(tree))
	refs, err := run("for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return err
	}
	tips := []string{m.Head, m.Index}
	for line := range strings.Lines(string(refs)) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		m.Refs = append(m.Refs, storedRef{Name: name, ID: id})
		tips = append(tips, id)
	}
	if err = m.checkRefs(); err != nil {
		return err
	}
	slices.Sort(tips)
	s.tips = []byte(strings.Join(slices.Compact(tips), "\n") + "\n")
	s.objects, err = checkRepository(ctx, s.git, s.repo, *m, s.tips, maxBytes, s.own)
	return err
}

// checkRepository checks every object of a repository and the trees that are
// written out of it, and counts the objects.
func checkRepository(ctx context.Context, g gitRunner, repo string, m stored, tips []byte, maxBytes int64, own bool) (int64, error) {
	count, err := checkObjectSizes(ctx, g, repo, tips, maxBytes)
	if err != nil {
		return 0, err
	}
	for _, tree := range []string{m.Head, m.Index} {
		if err := checkTree(ctx, g, repo, tree, own); err != nil {
			return 0, err
		}
	}
	// Git refuses a path here that it would refuse when the index is restored.
	if _, err = g.run(ctx, repo, "read-tree", "--dry-run", m.Index); err != nil {
		return 0, err
	}
	_, err = g.run(ctx, repo, "fsck", "--full", "--strict", "--no-reflogs", "--no-dangling", "--no-progress")
	return count, err
}

// maxUnpacked bounds what all of a history's objects unpack to, which Git reads
// through to check them: a small pack can hold objects of any size. One file's
// content may unpack to more than a saved session may hold. Git reads it in pieces,
// and nothing here writes it out. 16 GiB took 45 s to save and 81 s to restore on two
// processors, where a save at a deadline has more than a minute for it.
const maxUnpacked = 20 << 30

// checkObjectSizes counts the objects. It refuses more than maxUnpacked in all, and an
// object other than a file's content, which Git holds in memory, of more than maxBytes.
func checkObjectSizes(ctx context.Context, g gitRunner, repo string, tips []byte, maxBytes int64) (int64, error) {
	names, sizes := io.Pipe()
	listed := make(chan error, 1)
	go func() {
		err := g.stream(ctx, repo, bytes.NewReader(tips), sizes, "rev-list", "--objects", "--no-object-names", "--stdin")
		_ = sizes.CloseWithError(err)
		listed <- err
	}()
	sum := &objectSizes{}
	err := g.stream(ctx, repo, names, sum, "cat-file", "--batch-check=%(objecttype) %(objectsize)", "--buffer")
	_ = names.Close()
	if listErr := <-listed; listErr != nil {
		return 0, listErr
	}
	switch {
	case err != nil:
		return 0, err
	case sum.failed:
		return 0, errors.New("workspace: invalid Git object size")
	case sum.total > maxUnpacked:
		return 0, fmt.Errorf("%w: Git's objects unpack to %s", ErrByteLimit, mebibytes(sum.total))
	case sum.held > maxBytes:
		return 0, fmt.Errorf("%w: a Git object unpacks to %s", ErrByteLimit, mebibytes(sum.held))
	}
	return sum.count, nil
}

// objectSizes adds up the objects written to it, each a line of its type and size.
// held is the largest that Git holds in memory.
type objectSizes struct {
	count, total, held int64
	rest               []byte
	failed             bool
}

func (o *objectSizes) Write(data []byte) (int, error) {
	o.rest = append(o.rest, data...)
	for {
		line, after, whole := bytes.Cut(o.rest, []byte{'\n'})
		if !whole {
			o.rest = append(o.rest[:0], line...)
			return len(data), nil
		}
		kind, size, _ := strings.Cut(string(line), " ")
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64-o.total {
			o.failed, n = true, 0
		}
		o.count, o.total, o.rest = o.count+1, o.total+n, after
		if kind != "blob" {
			o.held = max(o.held, n)
		}
	}
}

// measurePack makes the pack once to learn its size, and keeps a small one.
func (s *Snapshot) measurePack(ctx context.Context, maxBytes int64) error {
	kept := &boundedio.Buffer{Max: packMemory, Truncate: true}
	size := &limitedWriter{to: kept, left: max(0, maxBytes)}
	err := s.packTo(ctx, size)
	if size.over {
		return fmt.Errorf("%w: the Git history takes more than the %s that the working files leave", ErrByteLimit, mebibytes(maxBytes))
	}
	if err != nil {
		return err
	}
	s.manifest.Pack = max(0, maxBytes) - size.left
	if !kept.Exceeded() {
		s.pack = kept.Bytes()
	}
	return nil
}

// packTo writes every object that the references, HEAD and the index need. It
// uses one thread, so it writes the same bytes again, and little memory.
func (s *Snapshot) packTo(ctx context.Context, out io.Writer) error {
	return s.git.stream(ctx, s.repo, bytes.NewReader(s.tips), out, "pack-objects", "--stdout", "--revs", "--quiet",
		"--threads=1", "--delta-base-offset")
}

// WriteTo writes the snapshot's parts.
func (s *Snapshot) WriteTo(ctx context.Context, sink Sink) error {
	if err := sink(manifestPart, int64(len(s.listing)), bytes.NewReader(s.listing)); err != nil {
		return err
	}
	if err := s.writePack(ctx, sink); err != nil {
		return err
	}
	for i, f := range s.manifest.Files {
		if s.contents != nil {
			if err := sink(filePart(i), f.Size, bytes.NewReader(s.contents[i])); err != nil {
				return err
			}
			continue
		}
		if err := f.writeTo(s.root, filePart(i), sink); err != nil {
			return err
		}
	}
	return nil
}

func (s *Snapshot) writePack(ctx context.Context, sink Sink) error {
	if s.pack != nil {
		return sink(packPart, s.manifest.Pack, bytes.NewReader(s.pack))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pack, out := io.Pipe()
	made := make(chan error, 1)
	go func() {
		err := s.packTo(ctx, out)
		_ = out.CloseWithError(err)
		made <- err
	}()
	err := sink(packPart, s.manifest.Pack, pack)
	_ = pack.Close()
	if err != nil {
		cancel()
		<-made
		return err
	}
	return <-made
}

func (f workingFile) writeTo(root, part string, sink Sink) error {
	file, err := os.Open(filepath.Join(root, filepath.FromSlash(f.Path)))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != f.Size || !info.ModTime().Equal(f.written) {
		return fmt.Errorf("workspace: %q changed while it was being copied; try again", f.Path)
	}
	return sink(part, f.Size, file)
}

// limitedWriter passes on at most left bytes.
type limitedWriter struct {
	to   io.Writer
	left int64
	over bool
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.left {
		w.over = true
		return 0, ErrByteLimit
	}
	w.left -= int64(len(data))
	return w.to.Write(data)
}

// readExclude reads the repository's own ignore rules.
func readExclude(root string) (string, error) {
	return readSmall(root, ".git/info/exclude", maxExclude, reasonExclude)
}

// readSmall reads a regular file of at most limit bytes, or nothing where there is none.
func readSmall(root, name string, limit int64, tooLarge string) (string, error) {
	info, err := sourceEntry(root, name)
	if err != nil || info == nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", &refusal{name, reasonSpecial}
	}
	if info.Size() > limit {
		return "", &refusal{name, tooLarge}
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	return string(data), err
}
