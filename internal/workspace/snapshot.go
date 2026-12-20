package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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
	Stopped  bool
	excludes string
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
	tips     []byte
	pack     []byte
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

// Metadata is the snapshot's committed revision.
func (s *Snapshot) Metadata() Metadata { return s.manifest.metadata() }

// Omitted is what a stopped visit's snapshot left out.
func (s *Snapshot) Omitted() Omissions { return s.omitted }

func (m stored) metadata() Metadata { return Metadata{Revision: m.Head, ObjectFormat: m.Format} }

// PrepareLocal is Prepare for a workspace on the user's own machine, with the
// excludes file that the user's Git applies (CaptureLocal).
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
	if info, err := sourceEntry(root, ".git"); err != nil || info == nil || !info.IsDir() {
		return nil, ErrNotRepository
	}
	s := &Snapshot{root: root}
	if s.scratch, err = privatefs.TempDir("", scratchPrefix+"capture-"); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	s.git = gitRunner{home: s.scratch, limit: maxListing, excludes: take.excludes}
	repo := filepath.Join(s.scratch, "repo")
	if err = s.link(ctx, repo); err != nil {
		return nil, err
	}
	run := func(a ...string) ([]byte, error) {
		return s.git.run(ctx, s.scratch, append([]string{"--git-dir=" + filepath.Join(repo, ".git"), "--work-tree=" + root}, a...)...)
	}
	if err = s.readGit(ctx, run, repo, maxBytes); err != nil {
		return nil, err
	}
	var omitted *Omissions
	if take.Stopped {
		omitted = &s.omitted
	}
	if s.manifest.Files, err = selectWorkingFiles(run, root, take.Ignored, omitted); err != nil {
		return nil, err
	}
	s.manifest.Exclude, err = readExclude(root)
	if err = omitted.leaveOut(err); err != nil {
		return nil, err
	}
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return nil, err
	}
	files := s.Size()
	if files > maxBytes {
		return nil, fmt.Errorf("%w: the working files take %s of %s", ErrByteLimit, mebibytes(files), mebibytes(maxBytes))
	}
	if err = s.measurePack(ctx, repo, maxBytes-files); err != nil {
		return nil, err
	}
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return nil, err
	}
	if s.Size() > maxBytes {
		return nil, fmt.Errorf("%w: it takes %s of %s", ErrByteLimit, mebibytes(s.Size()), mebibytes(maxBytes))
	}
	return s, nil
}

// link makes repo a repository with root's references and index, which reads
// Git's objects where they are.
func (s *Snapshot) link(ctx context.Context, repo string) error {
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
	// Without the objects, which stay where they are.
	if _, err := copyGit(s.root, repo, 1<<40, false); err != nil {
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
	return os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o600)
}

// readGit reads and checks the references, the index and every object they need.
func (s *Snapshot) readGit(ctx context.Context, run func(...string) ([]byte, error), repo string, maxBytes int64) error {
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
	if len(m.Refs) > maxRefs {
		return errors.New("workspace: too many Git references")
	}
	slices.Sort(tips)
	s.tips = []byte(strings.Join(slices.Compact(tips), "\n") + "\n")
	return checkRepository(ctx, s.git, repo, *m, s.tips, maxBytes)
}

// checkRepository checks every object of a repository and the trees that are
// written out of it.
func checkRepository(ctx context.Context, g gitRunner, repo string, m stored, tips []byte, maxBytes int64) error {
	if err := checkObjectSizes(ctx, g, repo, tips, maxBytes); err != nil {
		return err
	}
	for _, tree := range []string{m.Head, m.Index} {
		if err := checkTree(ctx, g, repo, tree); err != nil {
			return err
		}
	}
	_, err := g.run(ctx, repo, "fsck", "--full", "--strict", "--no-reflogs", "--no-dangling", "--no-progress")
	return err
}

// checkObjectSizes refuses an object that unpacks to more than maxBytes: a small
// pack can hold one of any size.
func checkObjectSizes(ctx context.Context, g gitRunner, repo string, tips []byte, maxBytes int64) error {
	names, sizes := io.Pipe()
	listed := make(chan error, 1)
	go func() {
		err := g.stream(ctx, repo, bytes.NewReader(tips), sizes, "rev-list", "--objects", "--no-object-names", "--stdin")
		_ = sizes.CloseWithError(err)
		listed <- err
	}()
	largest := &largestLine{}
	err := g.stream(ctx, repo, names, largest, "cat-file", "--batch-check=%(objectsize)", "--buffer")
	_ = names.Close()
	if listErr := <-listed; listErr != nil {
		return listErr
	}
	if err != nil {
		return err
	}
	if largest.failed {
		return errors.New("workspace: invalid Git object size")
	}
	if largest.size > maxBytes {
		return fmt.Errorf("%w: a Git object unpacks to %s", ErrByteLimit, mebibytes(largest.size))
	}
	return nil
}

// largestLine is the largest of the numbers written to it, one a line.
type largestLine struct {
	size   int64
	rest   []byte
	failed bool
}

func (l *largestLine) Write(data []byte) (int, error) {
	l.rest = append(l.rest, data...)
	for {
		line, after, whole := bytes.Cut(l.rest, []byte{'\n'})
		if !whole {
			l.rest = append(l.rest[:0], line...)
			return len(data), nil
		}
		n, err := strconv.ParseInt(string(line), 10, 64)
		if err != nil || n < 0 {
			l.failed = true
		}
		l.size, l.rest = max(l.size, n), after
	}
}

// measurePack makes the pack once to learn its size, and keeps a small one.
func (s *Snapshot) measurePack(ctx context.Context, repo string, maxBytes int64) error {
	kept := &boundedio.Buffer{Max: packMemory, Truncate: true}
	size := &limitedWriter{to: kept, left: maxBytes}
	err := s.packTo(ctx, repo, size)
	if size.over {
		return fmt.Errorf("%w: the Git history takes more than the %s that the working files leave", ErrByteLimit, mebibytes(maxBytes))
	}
	if err != nil {
		return err
	}
	s.manifest.Pack = maxBytes - size.left
	if !kept.Exceeded() {
		s.pack = kept.Bytes()
	}
	return nil
}

// packTo writes every object that the references, HEAD and the index need. It
// uses one thread, so it writes the same bytes again, and little memory.
func (s *Snapshot) packTo(ctx context.Context, repo string, out io.Writer) error {
	return s.git.stream(ctx, repo, bytes.NewReader(s.tips), out, "pack-objects", "--stdout", "--revs", "--quiet",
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
		err := s.packTo(ctx, filepath.Join(s.scratch, "repo"), out)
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
	const name = ".git/info/exclude"
	info, err := sourceEntry(root, name)
	if err != nil || info == nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", &refusal{name, reasonSpecial}
	}
	data, err := readBounded(filepath.Join(root, filepath.FromSlash(name)), maxExclude)
	if errors.Is(err, ErrByteLimit) {
		return "", &refusal{name, reasonExclude}
	}
	return string(data), err
}
