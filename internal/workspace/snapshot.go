package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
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
	Path string `json:"path"`
	Size int64  `json:"size"`
	Mode int64  `json:"mode"`
	// Tracked: Git tracks it, but the saved history doesn't hold it, as when the history
	// is left out. A restore adds it to the index again, as intent to add.
	Tracked bool `json:"tracked,omitempty"`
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
	// WithoutHistory leaves Git's history of a stopped visit out and WithoutFiles also the
	// files, each for the reason it gives: saving it failed before.
	WithoutHistory, WithoutFiles string
	// Again: reading the history took too long before, so it gets more of the time.
	Again bool
	// Hurried leaves the history out when it takes too long, as no other try follows.
	Hurried bool
	// Keep is room that the files leave for the open chat, and Spare the size of each
	// other chat, in the order they are saved. When room is short, the history goes
	// first, but only if that lets another chat in, then the other chats, then the
	// files and the open chat.
	Keep  int64
	Spare []int64
	// Packed: maxBytes is what the saved file's bound leaves, so what does not fit is
	// left out for that.
	Packed bool
	// Skip names files that an earlier try could not read to the end.
	Skip []string
	// Beforehand only lists what is known to be left out, in a workspace that is still
	// worked in. Nothing of it can be written.
	Beforehand bool
	excludes   string
	fault      func(op, path string) error
}

// Snapshot is a checked workspace whose size is known. Its Git objects and files
// are read when it is written, so nothing may change them in between.
type Snapshot struct {
	manifest stored
	listing  []byte
	omitted  Omissions
	tree
	git     gitRunner
	scratch string
	// repo is the scratch repository that reads root's objects. objects is how many
	// of them are saved.
	repo    string
	objects int64
	// large: a large file is stored as a difference, which a restore would need memory
	// for. Git stores it whole instead.
	large bool
	// lost is why Git's history is left out, if it is. tracked are then the files that
	// the workspace's index tracked, which the save keeps tracked.
	lost    string
	tracked map[string]bool
	// closeDirectories gives directories that the save opened their modes back.
	closeDirectories func()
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
	if s == nil {
		return
	}
	if s.closeDirectories != nil {
		s.closeDirectories()
	}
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
		if !f.Tracked {
			// Room for it to become tracked, when the history is left out later.
			total += trackedRow
		}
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
	// trackedRow is what marking a file tracked adds to the list of files.
	trackedRow = int64(len(`,"tracked":true`))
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
	s := &Snapshot{tree: tree{root: root, fenced: take.Stopped && !take.Beforehand, fault: take.fault}, own: !take.Stopped}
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
		if info, statErr := os.Lstat(root); os.IsNotExist(statErr) || statErr == nil && !info.IsDir() {
			return s, s.withoutFiles(ctx, reasonNoWorkspace, maxBytes)
		} else if take.WithoutFiles != "" {
			return s, s.withoutFiles(ctx, reasonNoFiles+take.WithoutFiles, maxBytes)
		}
		look, cancel := Share(ctx, 4)
		closed, modes, restore := s.openDirectories(look)
		s.closeDirectories = restore
		cancel()
		err = s.stoppedGit(ctx, take, maxBytes)
		s.nameWorktrees()
		s.nameDirectories(closed, modes)
	} else if err = s.link(ctx); err == nil {
		err = s.readGit(ctx, maxBytes)
	}
	if err != nil {
		return nil, err
	}
	run := func(a ...string) ([]byte, error) { return s.run(ctx, a...) }
	look, cancel := Share(ctx, 2)
	defer cancel()
	if s.manifest.Files, err = s.selectWorkingFiles(look, run, take, omitted, s.tracked, maxBytes); err != nil {
		return nil, err
	}
	if err = s.markTracked(ctx); err != nil {
		return nil, err
	}
	s.manifest.Exclude, err = s.readExclude()
	if _, refused := errors.AsType[*refusal](err); err != nil && !refused && take.Stopped {
		err = &refusal{excludeFile, reasonUnreadable}
	}
	if err = omitted.leaveOut(err); err != nil {
		return nil, err
	}
	if s.listing, err = marshalManifest(s.manifest); err != nil {
		return nil, err
	}
	if take.Stopped {
		if err = s.makeRoom(ctx, take, maxBytes); err != nil {
			return nil, err
		} else if take.Beforehand {
			return s, nil
		}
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
	if take.Packed {
		s.namePacked()
	}
	return s, nil
}

// namePacked names the saved file's bound for what this snapshot leaves out for
// room: less room than the volume is that bound's, whatever left it out.
func (s *Snapshot) namePacked() {
	for i, o := range s.omitted.Listed {
		if size, ok := strings.CutPrefix(o.Reason, reasonTooLarge); ok {
			s.omitted.Listed[i].Reason = reasonPacked + size
		} else if o.Reason == reasonHistory+reasonNoRoom {
			s.omitted.Listed[i].Reason = reasonHistory + reasonPacked
		}
	}
}

// nameDirectories names those the agent closed, which can't be listed, and those that
// were opened to save their files, whose modes aren't kept. Git's own are not.
func (s *Snapshot) nameDirectories(closed []string, modes map[string]fs.FileMode) {
	for _, name := range closed {
		if name != gitDir && !strings.HasPrefix(name, gitDir+"/") {
			_ = s.omitted.leaveOut(&refusal{name, reasonClosed})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		if name != gitDir && !strings.HasPrefix(name, gitDir+"/") && !slices.Contains(closed, name) {
			_ = s.omitted.leaveOut(&refusal{name, fmt.Sprintf(reasonModeNotKept, modes[name].Perm())})
		}
	}
}

// makeRoom fits what a stop saves in maxBytes beside the chats, as one plan decides:
// the open chat, then the working files, then the other chats, then Git's history.
func (s *Snapshot) makeRoom(ctx context.Context, take Selection, maxBytes int64) error {
	bySize := largestFirst(s.manifest.Files)
	r := room{limit: maxBytes, open: take.Keep, others: take.Spare, files: make([]int64, len(bySize))}
	for i, f := range bySize {
		r.files[i] = fileRoom(f)
		r.floor -= r.files[i]
	}
	if s.lost == "" {
		r.history = s.manifest.Pack + s.objects*packIndexRow
		r.floor += emptyHistory
	}
	r.floor += s.Needs() - r.history
	p := r.plan()
	switch {
	case r.history == 0 || p.history:
	case take.Beforehand:
		// Nothing is written beforehand: the forecast names what the save will do.
		s.omitted.first(gitDir, reasonHistory+reasonNoRoom)
	default:
		if err := s.withoutHistory(ctx, reasonNoRoom, maxBytes); err != nil {
			return err
		}
	}
	out := map[string]bool{}
	for _, f := range bySize[:p.leftOut] {
		out[f.Path] = true
		s.omitted.first(f.Path, fmt.Sprintf("%s, %s", reasonTooLarge, mebibytes(f.Size)))
	}
	s.manifest.Files = slices.DeleteFunc(s.manifest.Files, func(f workingFile) bool { return out[f.Path] })
	if s.lost != "" {
		s.omitted.first(gitDir, reasonHistory+s.lost)
	}
	return nil
}

func (s *Snapshot) run(ctx context.Context, a ...string) ([]byte, error) {
	return s.git.run(ctx, s.scratch,
		append([]string{"--git-dir=" + filepath.Join(s.repo, gitDir), "--work-tree=" + s.root}, a...)...)
}

// stoppedGit reads and measures the history of a stopped visit's workspace. When that
// is known not to be possible, it is replaced by one empty commit: losing it must not
// cost the files, and nobody can repair it any more. An error that may pass, such as
// Git killed for want of memory, is returned, so that another try follows.
func (s *Snapshot) stoppedGit(ctx context.Context, take Selection, maxBytes int64) error {
	s.lost = take.WithoutHistory
	if s.lost == "" {
		err := s.history(ctx, take, maxBytes)
		late := errors.Is(err, context.DeadlineExceeded)
		switch {
		case err == nil:
			s.nameUnfinished()
			return nil
		case ctx.Err() != nil:
			return err
		case take.Beforehand && (late || !refusesHistory(err)):
			// Nothing is known of it. The files are listed all the same.
			return s.link(ctx)
		case late && !take.Hurried, !late && !refusesHistory(err):
			return err
		}
		s.lost = whyNoHistory(err)
		if take.Packed && errors.Is(err, ErrByteLimit) {
			s.lost = reasonPacked
		}
	}
	s.tracked = s.lostIndex(ctx)
	if err := s.emptyGit(ctx); err != nil {
		return err
	}
	if err := s.readGit(ctx, maxBytes); err != nil {
		return err
	}
	return s.measurePack(ctx, maxBytes-s.Needs())
}

// withoutHistory replaces the history, which was saved, with one empty commit and keeps
// the files that were chosen.
func (s *Snapshot) withoutHistory(ctx context.Context, why string, maxBytes int64) error {
	files, exclude := s.manifest.Files, s.manifest.Exclude
	s.lost, s.tracked = why, s.lostIndex(ctx)
	for i := range files {
		files[i].Tracked = files[i].Tracked || s.tracked[files[i].Path]
	}
	if err := s.emptyGit(ctx); err != nil {
		return err
	}
	if err := s.readGit(ctx, maxBytes); err != nil {
		return err
	}
	s.manifest.Files, s.manifest.Exclude = files, exclude
	s.omitted.withoutHistory()
	return s.measurePack(ctx, maxBytes-s.Needs())
}

func whyNoHistory(err error) string {
	if u, ok := errors.AsType[*unsupported](err); ok {
		return u.reason
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it takes too long"
	case errors.Is(err, ErrByteLimit):
		return "it is too large"
	case errors.Is(err, ErrNotRepository):
		return "there is none"
	case errors.Is(err, ErrUnbornRepository):
		return "its branch has no commit"
	}
	return "it is damaged or of an unsupported kind"
}

// history reads, checks and measures the history in its share of ctx's time.
func (s *Snapshot) history(ctx context.Context, take Selection, maxBytes int64) error {
	// The rest of the time is for the files and the chats.
	within, cancel := Share(ctx, 2)
	if until, ok := ctx.Deadline(); ok && take.Again {
		cancel()
		within, cancel = context.WithTimeout(ctx, time.Until(until)*3/4)
	}
	defer cancel()
	read := func(link func(context.Context) error) error {
		err := link(within)
		if err == nil {
			err = s.readGit(within, maxBytes)
		}
		if err != nil {
			return err
		}
		start := time.Now()
		if err = s.measurePack(within, maxBytes-s.Needs()); err != nil {
			return err
		}
		// The pack is made once more when it is written.
		if until, ok := within.Deadline(); ok && time.Until(until) < time.Since(start) {
			return errSlowHistory
		}
		return nil
	}
	// Git ends in the same way for what is damaged as for a failure that passes.
	repeat := func(err error) bool {
		_, git := errors.AsType[*exec.ExitError](err)
		return git && within.Err() == nil && refusesHistory(err)
	}
	err := read(s.link)
	if repeat(err) {
		err = read(s.link)
	}
	if err != nil && within.Err() == nil && refusesHistory(err) && !errors.Is(err, ErrByteLimit) && !errors.Is(err, ErrNotRepository) {
		// The index can be all that is wrong, as in an unfinished merge.
		if headErr := read(s.indexFromHead); headErr == nil {
			err = nil
			if !s.unfinished() {
				s.omitted.first(".git/index", reasonIndex)
			}
		}
	}
	if err != nil && within.Err() != nil {
		return fmt.Errorf("%w: %w", within.Err(), err)
	}
	return err
}

// indexFromHead makes the scratch repository again, with HEAD's files as its index.
func (s *Snapshot) indexFromHead(ctx context.Context) error {
	if err := s.link(ctx); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.repo, gitDir, "index")); err != nil && !os.IsNotExist(err) {
		return err
	}
	_, err := s.run(ctx, "read-tree", headRef)
	return err
}

// nameUnfinished lists what a saved history doesn't keep of Git's own state.
func (s *Snapshot) nameUnfinished() {
	if s.unfinished() {
		s.omitted.first(gitDir, reasonUnfinished)
	}
	for _, name := range []string{"rebase-merge/autostash", "rebase-apply/autostash", "MERGE_AUTOSTASH"} {
		if exists(filepath.Join(s.root, gitDir, filepath.FromSlash(name))) {
			s.omitted.first(gitDir+"/"+name, reasonSetAside)
		}
	}
	// A log that is larger holds many.
	const stashes, maxStashLog = ".git/logs/refs/stash", 1 << 20
	if log, err := s.small(stashes, maxStashLog, reasonStash); err != nil || strings.Count(log, "\n") > 1 {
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
		at, err := s.small(trees+"/"+name+"/gitdir", maxExclude, reasonSpecial)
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
		func(name string) bool { return exists(filepath.Join(s.root, gitDir, name)) })
}

// withoutFiles makes the snapshot of a workspace whose files can't be saved for the
// reason why, so that a visit's chats are.
func (s *Snapshot) withoutFiles(ctx context.Context, why string, maxBytes int64) error {
	// Git needs a working tree that exists, and nothing is taken from it.
	s.root = filepath.Join(s.scratch, "none")
	if err := os.Mkdir(s.root, 0o700); err != nil {
		return err
	}
	if err := s.emptyGit(ctx); err != nil {
		return err
	}
	s.omitted = Omissions{onlyLost: s.omitted.onlyLost}
	s.omitted.first(".", why)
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

var errSlowHistory = fmt.Errorf("workspace: Git's history takes too long to write: %w", context.DeadlineExceeded)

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

// refusesHistory reports an error of what the repository holds, which another try would
// find again. Git that was killed or didn't start, and an access that failed, are none.
func refusesHistory(err error) bool {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode() > 0
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	_, start := errors.AsType[*exec.Error](err)
	_, path := errors.AsType[*fs.PathError](err)
	_, system := errors.AsType[syscall.Errno](err)
	return !start && !path && !system
}

// emptyGit makes the scratch repository one with an empty commit.
func (s *Snapshot) emptyGit(ctx context.Context) error {
	s.repo = filepath.Join(s.scratch, "empty")
	s.manifest, s.pack, s.objects = stored{Version: storedVersion, Format: sha1Format}, nil, 0
	if err := os.Mkdir(s.repo, 0o700); err != nil {
		return err
	}
	s.large = false
	for _, a := range [][]string{{"init", quietFlag, "--template=", "--object-format=" + sha1Format, "--initial-branch=main"},
		{"commit", quietFlag, "--allow-empty", "--message", "Files saved by Sproozi without their Git history"}} {
		if _, err := s.git.run(ctx, s.repo, a...); err != nil {
			return err
		}
	}
	return nil
}

// lostIndex is the set of files that root's own index tracks, for a save that leaves its
// history out. An index that can't be read is named: what it tracked, and .gitignore
// matches, can't be told apart from what is ignored.
func (s *Snapshot) lostIndex(ctx context.Context) map[string]bool {
	// entry gives no information and no error for a path that isn't there.
	if info, err := s.entry(gitDir + "/index"); err != nil || info == nil {
		return nil
	}
	names, err := []byte(nil), s.link(ctx)
	if err == nil {
		names, err = s.run(ctx, "ls-files", "--cached", "-z")
	}
	if err != nil {
		s.omitted.first(gitDir+"/index", reasonTrackedUnread)
		return nil
	}
	tracked := map[string]bool{}
	for _, name := range splitZero(names) {
		tracked[name] = true
	}
	return tracked
}

// markTracked marks the files that the index tracks but whose content the saved history
// doesn't hold: those of an index that was lost with its history, and those added with
// intent to add.
func (s *Snapshot) markTracked(ctx context.Context) error {
	cached, err := s.run(ctx, "ls-files", "--cached", "-z")
	if err != nil {
		return err
	}
	inTree, err := s.run(ctx, "ls-tree", "-r", "-z", "--name-only", s.manifest.Index)
	if err != nil {
		return err
	}
	intent := map[string]bool{}
	for _, name := range splitZero(cached) {
		intent[name] = true
	}
	for _, name := range splitZero(inTree) {
		delete(intent, name)
	}
	for i, f := range s.manifest.Files {
		s.manifest.Files[i].Tracked = s.tracked[f.Path] || intent[f.Path]
	}
	return nil
}

// link makes the scratch repository one with root's references and index, which
// reads Git's objects where they are.
func (s *Snapshot) link(ctx context.Context) error {
	if info, err := s.entry(gitDir); err == nil && (info == nil || !info.IsDir()) {
		return ErrNotRepository
	} else if _, refused := errors.AsType[*refusal](err); refused {
		return ErrNotRepository
	} else if err != nil {
		return err
	}
	s.repo = filepath.Join(s.scratch, "repo")
	repo := s.repo
	// What an earlier one wrote goes, as Git checks every object that is there.
	if err := os.RemoveAll(repo); err != nil {
		return err
	}
	// Only this value of the source configuration is read, and no command runs
	// with it.
	if _, err := s.entry(".git/config"); err != nil {
		return err
	}
	format := sha1Format
	if configured, err := s.git.run(ctx, s.scratch, "config", "--no-includes", "--file",
		filepath.Join(s.root, gitDir, "config"), "--get", "extensions.objectFormat"); err == nil {
		format = strings.TrimSpace(string(configured))
	}
	if format != sha1Format && format != sha256Format {
		return errors.New("workspace: unsupported Git object format")
	}
	s.manifest = stored{Version: storedVersion, Format: format}
	if err := os.Mkdir(repo, 0o700); err != nil {
		return err
	}
	if _, err := s.git.run(ctx, repo, "init", quietFlag, "--template=", "--object-format="+format); err != nil {
		return err
	}
	objects := filepath.ToSlash(filepath.Join(s.root, gitDir, "objects"))
	if strings.ContainsAny(objects, "\r\n") {
		return errors.New("workspace: the repository's path contains a line break")
	}
	info := filepath.Join(repo, gitDir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	return s.copyMetadata(ctx, repo)
}

// readGit reads and checks the references, the index and every object they need.
func (s *Snapshot) readGit(ctx context.Context, maxBytes int64) error {
	run := func(a ...string) ([]byte, error) { return s.run(ctx, a...) }
	head, err := run("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil && refusesHistory(err) {
		return ErrUnbornRepository
	} else if err != nil {
		return err
	}
	branch, _ := run("symbolic-ref", quietFlag, "HEAD")
	if err = checkIndexLayout(run); err != nil {
		return err
	}
	tree, err := run("write-tree")
	if err != nil {
		return err
	}
	m := &s.manifest
	m.Head, m.Branch, m.Index = strings.TrimSpace(string(head)), strings.TrimSpace(string(branch)), strings.TrimSpace(string(tree))
	if m.Refs, err = listRefs(run); err != nil {
		return err
	}
	tips := []string{m.Head, m.Index}
	for _, ref := range m.Refs {
		tips = append(tips, ref.ID)
	}
	if err = m.checkRefs(); err != nil {
		return err
	}
	slices.Sort(tips)
	s.tips = []byte(strings.Join(slices.Compact(tips), "\n") + "\n")
	sizes, err := checkRepository(ctx, s.git, s.repo, *m, s.tips, maxBytes, s.own)
	if err == nil {
		s.objects, s.large = sizes.count, sizes.large
	}
	return err
}

func listRefs(run func(...string) ([]byte, error)) ([]storedRef, error) {
	out, err := run("for-each-ref", "--format=%(objectname) %(refname)")
	var refs []storedRef
	for line := range strings.Lines(string(out)) {
		id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		refs = append(refs, storedRef{Name: name, ID: id})
	}
	return refs, err
}

// checkRepository checks every object of a repository and the trees that are
// written out of it, and counts the objects.
func checkRepository(ctx context.Context, g gitRunner, repo string, m stored, tips []byte, maxBytes int64, own bool) (*objectSizes, error) {
	sizes, err := checkObjectSizes(ctx, g, repo, tips, maxBytes)
	if err != nil {
		return nil, err
	}
	for _, tree := range []string{m.Head, m.Index} {
		if err := checkTree(ctx, g, repo, tree, own); err != nil {
			return nil, err
		}
	}
	// Git refuses a path here that it would refuse when the index is restored.
	if _, err = g.run(ctx, repo, "read-tree", "--dry-run", m.Index); err != nil {
		return nil, err
	}
	_, err = g.run(ctx, repo, "fsck", "--full", "--strict", "--no-reflogs", "--no-dangling", "--no-progress")
	return sizes, err
}

// maxUnpacked bounds what all of a history's objects unpack to, which Git reads
// through to check them: a small pack can hold objects of any size. One file's
// content may unpack to more than a saved session may hold. Git reads it in pieces,
// and nothing here writes it out. 16 GiB took 45 s to save and 81 s to restore on two
// processors, where a save at a deadline has more than a minute for it.
const maxUnpacked = 20 << 30

// checkObjectSizes counts the objects. It refuses more than maxUnpacked in all, and an
// object other than a file's content, which Git holds in memory, of more than maxBytes.
func checkObjectSizes(ctx context.Context, g gitRunner, repo string, tips []byte, maxBytes int64) (*objectSizes, error) {
	names, sizes := io.Pipe()
	listed := make(chan error, 1)
	go func() {
		err := g.stream(ctx, repo, bytes.NewReader(tips), sizes, "rev-list", "--objects", "--no-object-names", "--stdin")
		_ = sizes.CloseWithError(err)
		listed <- err
	}()
	sum := &objectSizes{}
	err := g.stream(ctx, repo, names, sum, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(deltabase) %(objectname)", "--buffer")
	_ = names.Close()
	if listErr := <-listed; listErr != nil {
		return nil, listErr
	}
	switch {
	case err != nil:
		return nil, err
	case sum.failed:
		return nil, errors.New("workspace: invalid Git object size")
	case sum.total > maxUnpacked:
		return nil, fmt.Errorf("%w: Git's objects unpack to %s", ErrByteLimit, mebibytes(sum.total))
	case sum.held > maxBytes:
		return nil, fmt.Errorf("%w: a Git object unpacks to %s", ErrByteLimit, mebibytes(sum.held))
	}
	for base := range sum.bases {
		sum.large = sum.large || sum.big[base]
	}
	sum.bases, sum.big = nil, nil
	return sum, nil
}

// objectSizes adds up the objects written to it, each a line of its type, its size, the
// object that it is stored as a difference from, or zeros, and its name.
// held is the largest that Git holds in memory.
type objectSizes struct {
	count, total, held int64
	rest               []byte
	failed             bool
	// large: a difference from another object, or the other, is over bigFile. A restore
	// holds both whole in memory.
	large bool
	// bases are the objects that others are stored as differences from, and big those
	// over bigFile.
	bases, big map[string]bool
}

func (o *objectSizes) Write(data []byte) (int, error) {
	o.rest = append(o.rest, data...)
	for {
		line, after, whole := bytes.Cut(o.rest, []byte{'\n'})
		if !whole {
			o.rest = append(o.rest[:0], line...)
			return len(data), nil
		}
		kind, rest, _ := strings.Cut(string(line), " ")
		size, rest, _ := strings.Cut(rest, " ")
		base, name, _ := strings.Cut(rest, " ")
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64-o.total {
			o.failed, n = true, 0
		}
		o.count, o.total, o.rest = o.count+1, o.total+n, after
		if kind != "blob" {
			o.held = max(o.held, n)
		}
		delta := strings.Trim(base, "0") != ""
		o.large = o.large || delta && n > bigFile
		if o.bases == nil {
			o.bases, o.big = map[string]bool{}, map[string]bool{}
		}
		if delta {
			o.bases[base] = true
		}
		if n > bigFile {
			o.big[name] = true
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
	args := []string{"pack-objects", "--stdout", "--revs", quietFlag, "--threads=1", "--delta-base-offset"}
	if s.large {
		// A file over bigFile stored as a difference from another needs both in memory
		// on restore. Written again, it is whole, as bigFile keeps it out of the search
		// for differences, whose memory these settings bound.
		args = append([]string{"-c", "pack.deltaCacheSize=1", "-c", "pack.windowMemory=16m", "-c", "core.deltaBaseCacheLimit=16m"},
			append(args, "--no-reuse-delta")...)
	}
	return s.git.stream(ctx, s.repo, bytes.NewReader(s.tips), out, args...)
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
		if err := f.writeTo(s.tree, filePart(i), sink); err != nil {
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

// Changed is a file that could not be read to its end after the manifest said that it
// is there. Another try leaves it out (Selection.Skip).
type Changed struct {
	Path string
	err  error
}

func (c *Changed) Error() string {
	return fmt.Sprintf("workspace: %q changed while it was being copied; try again: %v", c.Path, c.err)
}
func (c *Changed) Unwrap() error { return c.err }

func (f workingFile) writeTo(from tree, part string, sink Sink) error {
	file, info, err := from.open(filepath.Join(from.root, filepath.FromSlash(f.Path)))
	if err != nil {
		return &Changed{f.Path, err}
	}
	defer func() { _ = file.Close() }()
	if !info.Mode().IsRegular() || info.Size() != f.Size || !info.ModTime().Equal(f.written) {
		return &Changed{f.Path, errors.New("it is another one")}
	}
	body := &boundedio.Watched{From: file}
	if err = sink(part, f.Size, body); err != nil && body.Err != nil {
		return &Changed{f.Path, err}
	}
	return err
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

const excludeFile = ".git/info/exclude"

// readExclude reads the repository's own ignore rules.
func (t tree) readExclude() (string, error) { return t.small(excludeFile, maxExclude, reasonExclude) }
