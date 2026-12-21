// Package checkpoint saves a stopped session: its unfinished Git workspace and every
// conversation of its agent. Authority and launch configuration are supplied
// independently by each placement.
package checkpoint

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/andrewmccall/sproozi/internal/boundedio"
	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/strictjson"
	"github.com/andrewmccall/sproozi/internal/workspace"
)

// A saved session is a tar stream compressed with zstd. Its first entry says what
// it holds; the workspace's parts follow, and then the agent's chat files, each at
// its path below the agent's home. It is written and read in one pass, so neither
// needs more memory for a large session (ADR 0103).
const (
	FormatVersion = 3
	summaryEntry  = "sproozi.json"
	workspaceDir  = "workspace/"
	chatsDir      = "chats/"
	// archiveWindow is how far back the compression finds a repeat, such as a
	// picture sent twice. It is most of the memory both directions need.
	archiveWindow = 8 << 20
	// maxSummary bounds the first entry.
	maxSummary = 1 << 20
	// maxOverhead is more than the headers and padding of as many entries as an
	// archive can have.
	maxOverhead = 128 << 20
	// maxFinalText bounds a task's answer.
	maxFinalText = 32 << 10
)

// MaxRoom is the most that a saved session can hold, as the largest volume a session can
// have. A placement checks one against its own volume before it restores it.
const MaxRoom = 4 << 30

// Summary is the first entry. The checkpoint helper writes it once the agent is
// gone, so the host believes it and reads no conversation. The texts in it can
// still be the agent's own.
type Summary struct {
	Version int `json:"version"`
	// Harness is empty for a workspace that no agent has worked in yet.
	Harness harness.NativeKind `json:"harness,omitempty"`
	// Bytes is how much the other entries hold.
	Bytes int64 `json:"bytes"`
	// Room is how much a restore writes.
	Room int64 `json:"room"`
	Open
	Workspace workspace.Metadata `json:"workspace"`
	// Omitted are the entries of the working tree that were left out.
	Omitted *workspace.Omissions `json:"omitted,omitempty"`
	// LeftOut are the chat files that were.
	LeftOut *LeftOut `json:"leftOut,omitempty"`
}

// Open is the conversation that a resumed session opens.
type Open struct {
	// ThreadID is empty when the next visit begins a new one.
	ThreadID string `json:"threadId,omitempty"`
	TurnID   string `json:"turnId,omitempty"`
	// Interrupted: that turn was stopped before it ended, so it is not a
	// completed one (ADR 0101).
	Interrupted bool `json:"interrupted,omitempty"`
	// FinalText is a task's answer, cut at 32 KiB.
	FinalText    string `json:"finalText,omitempty"`
	FinalTextCut bool   `json:"finalTextCut,omitempty"`
	// Unopened is the conversation that was open, when it can't be opened again.
	// Its file is saved as it is unless LeftOut names it too, and Path is empty
	// when the agent deleted it.
	Unopened *LeftOutFile `json:"unopened,omitempty"`
}

// Contents is what Write saves.
type Contents struct {
	Harness   harness.NativeKind
	Workspace *workspace.Snapshot
	// Home is the agent's home, or empty when it has none yet.
	Home string
	Open Open
	// Skip names chat files that an earlier try could not read to the end.
	Skip []string
	// OnlyOpen leaves out every other chat than the one to open, and WithoutAll that one
	// too, each for the reason it gives: saving them failed before.
	OnlyOpen, WithoutAll string
	// unreadable: the conversation to open can't be read.
	unreadable bool
	// packed: room is what the saved file's bound leaves, so a chat that does not fit,
	// but would in volume, the room without that bound, is left out for that.
	packed bool
	volume int64
	// begin, if set, is told whose part is written.
	begin func(Part)
	// files is used instead of the home that Home names.
	files fs.FS
	// chats are used instead of Home's.
	chats []chatFile
}

// Write saves contents, of at most maxBytes before compression, to w. It changes
// nothing that it reads. A chat file that can't be saved is left out and named in
// the summary; *ChatChanged is one that only failed once the summary was written.
func Write(ctx context.Context, w io.Writer, c Contents, maxBytes int64) (Summary, error) {
	z, err := zstd.NewWriter(w, zstd.WithWindowSize(archiveWindow), zstd.WithEncoderConcurrency(1),
		zstd.WithLowerEncoderMem(true))
	if err != nil {
		return Summary{}, err
	}
	s, err := c.writeTar(ctx, z, maxBytes)
	if closeErr := z.Close(); err == nil {
		err = closeErr
	}
	return s, err
}

func (c Contents) writeTar(ctx context.Context, w io.Writer, maxBytes int64) (Summary, error) {
	s := Summary{Version: FormatVersion, Harness: c.Harness, Open: c.Open, Workspace: c.Workspace.Metadata()}
	if o := c.Workspace.Omitted(); o.Count > 0 {
		s.Omitted = &o
	}
	room := maxBytes - c.Workspace.Needs()
	if room < 0 {
		return s, fmt.Errorf("%w: %w", errArtifactTooLarge, workspace.ErrByteLimit)
	}
	files, left, name := c.chats, &LeftOut{}, func(*LeftOutFile) {}
	if c.Home != "" {
		h, err := harness.Managed(c.Harness)
		if err != nil {
			return s, err
		}
		home, end, reason := c.home()
		defer end()
		if reason != "" {
			left.add(chatFile{path: "."}, reason)
		}
		// Most of the time is for writing what was chosen.
		look, cancel := workspace.Share(ctx, 4)
		defer cancel()
		if files, err = readChats(look, home, c, h.Chats, room, left); err != nil {
			return s, err
		}
		rules := newChatRules(h.Chats)
		files = slices.DeleteFunc(choose(look, files, h.Chats, c.Open.ThreadID, room, left), func(f chatFile) bool {
			reason := rules.accept(f.path, f.size, room)
			if reason != "" {
				left.add(f, reason)
			}
			return reason != ""
		})
		name = func(f *LeftOutFile) { f.nameIn(home, h.Chats) }
	}
	s.Bytes, s.Room = c.Workspace.Size(), c.Workspace.Needs()
	for _, f := range files {
		s.Bytes, s.Room = s.Bytes+f.size, s.Room+f.size
	}
	if s.ThreadID != "" {
		// A chat opens only with its transcript, not with the files beside it.
		if i := slices.IndexFunc(files, func(f chatFile) bool { return f.chat == s.ThreadID && f.row() }); i < 0 || c.unreadable {
			s.Open = Open{Unopened: unopened(s.ThreadID, files, left, c.unreadable)}
			name(s.Unopened)
		}
	}
	if left.Count > 0 {
		s.LeftOut = left
		for i := range left.Listed {
			name(&left.Listed[i])
			if c.packed && left.Listed[i].Reason == leftTooLarge && c.Workspace.Needs()+left.Listed[i].Bytes <= c.volume {
				left.Listed[i].Reason = leftPacked
			}
		}
	}
	if err := s.check(); err != nil {
		return s, err
	}
	first, err := json.Marshal(s)
	if err != nil {
		return s, err
	}
	out := tar.NewWriter(w)
	put := func(name string, size int64, written time.Time, body io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := out.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: size, Typeflag: tar.TypeReg, ModTime: written, Format: tar.FormatPAX}); err != nil {
			return err
		}
		n, err := io.CopyN(out, timed{ctx, body}, size)
		if err != nil {
			return fmt.Errorf("checkpoint: %s has %d of its %d bytes: %w", name, n, size, err)
		}
		return nil
	}
	if err = put(summaryEntry, int64(len(first)), time.Time{}, bytes.NewReader(first)); err != nil {
		return s, err
	}
	begin := func(p Part) {
		if c.begin != nil {
			c.begin(p)
		}
	}
	begin(PartWorkspace)
	if err = c.Workspace.WriteTo(ctx, func(name string, size int64, body io.Reader) error {
		return put(workspaceDir+name, size, time.Time{}, body)
	}); err != nil {
		return s, err
	}
	begin(PartChats)
	for _, f := range files {
		if err = f.put(put); err != nil {
			return s, err
		}
	}
	return s, out.Close()
}

// home is the agent's home, which it can have removed or replaced: then it has no
// chats. One that can't be read gives a reason.
func (c Contents) home() (fs.FS, func(), string) {
	if c.files != nil {
		return c.files, func() {}, ""
	}
	return openHome(c.Home)
}

// chatBytes is what the open chat holds, and each other chat in the order they are
// saved. The workspace leaves room for them: its files beside the open chat, and its
// history beside the others when that lets one more in.
func (c Contents) chatBytes(ctx context.Context) (open int64, others []int64) {
	h, err := harness.Managed(c.Harness)
	if c.Home == "" || c.WithoutAll != "" || err != nil {
		return 0, nil
	}
	home, end, _ := c.home()
	defer end()
	look, cancel := workspace.Share(ctx, 8)
	defer cancel()
	files, err := listChats(look, home, c, h.Chats, maxChatEntries, &LeftOut{})
	if err != nil {
		return 0, nil
	}
	sizes, last := map[string]int64{}, map[string]time.Time{}
	for _, f := range files {
		sizes[f.chat] += f.size
		if at, known := last[f.chat]; !known || f.written.After(at) {
			last[f.chat] = f.written
		}
	}
	open = sizes[c.Open.ThreadID]
	if c.OnlyOpen != "" {
		return open, nil
	}
	for _, chat := range inOrder(last, c.Open.ThreadID) {
		if chat != c.Open.ThreadID || c.Open.ThreadID == "" {
			others = append(others, sizes[chat])
		}
	}
	return open, others
}

type noFiles struct{}

func (noFiles) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

func openHome(name string) (fs.FS, func(), string) {
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		return noFiles{}, func() {}, ""
	}
	if err == nil {
		var home *os.Root
		if home, err = os.OpenRoot(name); err == nil {
			return ownFiles{home.FS(), home}, func() { _ = home.Close() }, ""
		}
	}
	return noFiles{}, func() {}, leftUnreadable
}

// ownFiles lets the owner of a file read it.
type ownFiles struct {
	fs.FS
	root *os.Root
}

func (o ownFiles) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(o.FS, name) }
func (o ownFiles) Lstat(name string) (fs.FileInfo, error)     { return o.root.Lstat(name) }
func (o ownFiles) ReadLink(name string) (string, error)       { return o.root.Readlink(name) }
func (o ownFiles) Open(name string) (fs.File, error) {
	file, err := o.FS.Open(name)
	if !errors.Is(err, fs.ErrPermission) {
		return file, err
	}
	info, statErr := o.root.Lstat(name)
	if statErr != nil || !info.Mode().IsRegular() || o.root.Chmod(name, workspace.OwnMode(info)|0o400) != nil {
		return file, err
	}
	// What is open stays readable when its mode is given back.
	file, err = o.FS.Open(name)
	_ = o.root.Chmod(name, workspace.OwnMode(info))
	return file, err
}

func (f chatFile) put(put func(string, int64, time.Time, io.Reader) error) error {
	file, err := f.open()
	if err != nil {
		return &ChatChanged{Path: f.path, Err: err}
	}
	defer func() { _ = file.Close() }()
	body := &boundedio.Watched{From: file}
	if err = put(chatsDir+f.path, f.size, f.written, body); err != nil && body.Err != nil {
		return &ChatChanged{Path: f.path, Err: body.Err}
	}
	return err
}

// Reader reads a saved session once, from its start. Either Check or Restore reads
// the rest of it.
type Reader struct {
	Summary Summary
	chats   harness.Chats
	tar     *tar.Reader
	raw     *bounded
	left    int64
	max     int64
	close   func()
	// from is the stored file, as far as it was read.
	from *digested
	// older: a release before 0.4.0 saved it, with one chat.
	older bool
}

// digested counts and digests what is read of a stored file.
type digested struct {
	*bufio.Reader
	sum  hash.Hash
	size int64
}

func newDigested(from io.Reader) *digested {
	d := &digested{sum: sha256.New()}
	d.Reader = bufio.NewReader(io.TeeReader(from, d))
	return d
}

func (d *digested) Write(data []byte) (int, error) {
	d.size += int64(len(data))
	return d.sum.Write(data)
}

// errArtifactTooLarge is a state whose artifact is larger than the limit.
var errArtifactTooLarge = fmt.Errorf("checkpoint: artifact exceeds byte limit: %w", harness.ErrStateTooLarge)

var errInvalid = errors.New("checkpoint: invalid saved session")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errInvalid}, args...)...)
}

// NewReader reads the summary of a saved session that unpacks to at most maxBytes.
// It also reads what releases before 0.4.0 saved.
func NewReader(from io.Reader, maxBytes int64) (*Reader, error) {
	file := newDigested(from)
	old, err := isLegacy(file.Reader)
	if err != nil {
		return nil, err
	}
	if old {
		pipe, err := readLegacy(file)
		if err != nil {
			return nil, err
		}
		r, err := newReader(pipe, func() { _ = pipe.Close() }, file, maxBytes)
		if r != nil {
			r.older = true
		}
		return r, err
	}
	z, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(archiveWindow))
	if err != nil {
		return nil, err
	}
	return newReader(z, z.Close, file, maxBytes)
}

// newReader reads the tar stream of a stored file, and ends it with end.
func newReader(stream io.Reader, end func(), file *digested, maxBytes int64) (*Reader, error) {
	r := &Reader{max: maxBytes, close: end, from: file, raw: &bounded{from: stream, left: 2 * maxSummary}}
	r.tar = tar.NewReader(r.raw)
	if err := r.readSummary(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// Close ends the reading.
func (r *Reader) Close() { r.close() }

var chatUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (r *Reader) readSummary() error {
	r.left = maxSummary
	name, _, body, err := r.next()
	if err != nil {
		return invalid("%w", err)
	}
	if name != summaryEntry {
		return invalid("it does not begin with its summary")
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return invalid("%w", err)
	}
	var version struct {
		Version int `json:"version"`
	}
	if err = json.Unmarshal(data, &version); err != nil {
		return invalid("%w", err)
	}
	if version.Version != FormatVersion {
		return invalid("version %d is not supported; a newer Sproozi may read it", version.Version)
	}
	s := &r.Summary
	if err = strictjson.Decode(data, 8, s); err != nil {
		return invalid("summary: %w", err)
	}
	if s.Harness != "" {
		h, err := harness.Managed(s.Harness)
		if err != nil {
			return invalid("%w", err)
		}
		r.chats = h.Chats
	}
	if err = s.check(); err != nil {
		return err
	}
	if s.Room > r.max {
		return fmt.Errorf("%w: it holds %.1f MiB, and the limit is %.1f MiB", errArtifactTooLarge,
			float64(s.Room)/(1<<20), float64(r.max)/(1<<20))
	}
	r.left = s.Bytes
	r.raw.left += s.Bytes + maxOverhead
	return nil
}

// next reads an entry's header: a regular file that no header option makes
// something else, within what the archive says it holds.
func (r *Reader) next() (string, *tar.Header, io.Reader, error) {
	h, err := r.tar.Next()
	if err != nil {
		return "", nil, nil, err
	}
	for key := range h.PAXRecords {
		if key != "path" && key != "mtime" {
			return "", nil, nil, invalid("entry option %q", key)
		}
	}
	if h.Typeflag != tar.TypeReg || h.Linkname != "" || h.Mode != 0o600 || h.Size < 0 {
		return "", nil, nil, invalid("entry %q is no regular file", harness.Printable(h.Name, 200))
	}
	if h.Size > r.left {
		return "", nil, nil, invalid("it holds more than it says")
	}
	r.left -= h.Size
	return h.Name, h, r.tar, nil
}

// Check reads the rest without writing it, and reports anything that Restore would
// refuse, except for Git's objects.
func (r *Reader) Check() error {
	if _, err := workspace.Check(r.Workspace); err != nil {
		return err
	}
	return r.eachChat(func(string, time.Time, io.Reader) error { return nil })
}

// Workspace is the source of the workspace's parts.
func (r *Reader) Workspace() (string, int64, io.Reader, error) {
	name, h, body, err := r.next()
	if err != nil {
		return "", 0, nil, err
	}
	part, ok := strings.CutPrefix(name, workspaceDir)
	if !ok {
		return "", 0, nil, invalid("unexpected entry %q", harness.Printable(name, 200))
	}
	return part, h.Size, body, nil
}

// eachChat passes the chat files on, and then checks that nothing follows them.
func (r *Reader) eachChat(write func(name string, written time.Time, body io.Reader) error) error {
	rules, opens := newChatRules(r.chats), r.Summary.ThreadID == ""
	for {
		name, h, body, err := r.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutPrefix(name, chatsDir)
		if !ok || rules.accept(name, h.Size, h.Size) != "" {
			return invalid("unexpected entry %q", harness.Printable(h.Name, 200))
		}
		chat, _, _ := r.chats.Chat(name)
		opens = opens || chat == r.Summary.ThreadID && chatFile{path: name}.row()
		if err = write(name, h.ModTime, body); err != nil {
			return err
		}
	}
	if !opens {
		return invalid("it lacks the transcript of the chat to open")
	}
	if r.left != 0 {
		return invalid("it holds less than it says")
	}
	if n, err := io.Copy(io.Discard, r.raw); err != nil || n != 0 {
		return invalid("data follows its end: %v", err)
	}
	if _, err := io.Copy(io.Discard, r.from); err != nil {
		return invalid("%w", err)
	}
	return nil
}

// Metadata describes the stored file, once Check or Restore has read all of it.
func (r *Reader) Metadata() Metadata {
	s := r.Summary
	return Metadata{Harness: s.Harness, ThreadID: s.ThreadID, TurnID: s.TurnID, Interrupted: s.Interrupted,
		SHA256: hex.EncodeToString(r.from.sum.Sum(nil)), Bytes: int(r.from.size), Unpacked: s.Room, Workspace: s.Workspace,
		Unopened: s.Unopened, LeftOut: s.LeftOut, OnlyOpen: r.older}
}

// Restore publishes the workspace and the chat files for harness kind below
// target, which must not exist and whose parent only the caller writes to. It
// appears only once it is complete and the stored file had that digest, unless
// digest is empty. The caller bounds Git's time and memory.
func (r *Reader) Restore(ctx context.Context, kind harness.NativeKind, target, digest string) error {
	if r.Summary.Harness != "" && r.Summary.Harness != kind {
		return invalid("it is a session of another agent")
	}
	directory, err := harness.NativeDirectory(kind)
	if err != nil {
		return err
	}
	target, staging, err := stageBeside(target)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if _, err = workspace.Publish(ctx, r.Workspace, filepath.Join(staging, "workspace"), r.max); err != nil {
		return err
	}
	if err = os.Mkdir(filepath.Join(staging, directory), 0o700); err != nil {
		return err
	}
	if err = r.restoreChats(filepath.Join(staging, directory)); err != nil {
		return err
	}
	if digest != "" && r.Metadata().SHA256 != digest {
		return invalid("its digest is another one")
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return errors.New("checkpoint: destination appeared during restore")
	}
	return os.Rename(staging, target)
}

func restoreChat(home *os.Root, name string, written time.Time, body io.Reader) error {
	if err := home.MkdirAll(path.Dir(name), 0o700); err != nil {
		return err
	}
	file, err := home.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, body)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return home.Chtimes(name, written, written)
}

// restoreChats writes the chat files below directory. The root it opens there is closed
// before it returns, as Windows renames no directory that is open below it.
func (r *Reader) restoreChats(directory string) error {
	home, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer func() { _ = home.Close() }()
	if err = home.Chmod(".", 0o700); err != nil {
		return err
	}
	return r.eachChat(func(name string, written time.Time, body io.Reader) error {
		return restoreChat(home, name, written, body)
	})
}

// stageBeside makes a private directory beside target, whose parent it resolves.
func stageBeside(target string) (resolved, staging string, err error) {
	if target, err = filepath.Abs(target); err != nil {
		return "", "", err
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return "", "", errors.New("checkpoint: destination must not exist")
	}
	info, err := os.Lstat(filepath.Dir(target))
	if err != nil || !info.IsDir() {
		return "", "", errors.New("checkpoint: destination parent must be a real owned directory")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return "", "", err
	}
	if staging, err = os.MkdirTemp(parent, ".sproozi-checkpoint-"); err != nil {
		return "", "", err
	}
	// The parent's fsGroup can add setgid.
	if err = os.Chmod(staging, 0o700); err != nil {
		_ = os.RemoveAll(staging)
		return "", "", err
	}
	return filepath.Join(parent, filepath.Base(target)), staging, nil
}

// bounded fails once more than left bytes were read: a small archive can unpack
// without end.
type bounded struct {
	from io.Reader
	left int64
}

func (b *bounded) Read(data []byte) (int, error) {
	if b.left <= 0 {
		return 0, invalid("it is longer than it says")
	}
	n, err := b.from.Read(data[:min(int64(len(data)), b.left)])
	b.left -= int64(n)
	return n, err
}
