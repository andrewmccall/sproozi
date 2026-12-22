package checkpoint

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/andrewmccall/sproozi/internal/harness"
)

const (
	// maxChatFiles is how many chat files one archive holds.
	maxChatFiles = 20000
	// maxChatEntries bounds how many names one look at a native home reads.
	maxChatEntries = 200000
	maxFirstRow    = 1 << 20
)

// Why a chat file is left out. Each completes "CHAT was not saved: ".
const (
	leftTooLarge   = "it does not fit in the space that is left"
	leftPacked     = "the saved file has no room left for it: maxCheckpointBytes bounds its size"
	leftTooMany    = "the session has too many chat files"
	leftNotRegular = "it is not a regular file"
	leftUnreadable = "it could not be read"
	leftNoRow      = "it has no complete row"
	leftName       = "its name is not one that can be restored"
	leftChanged    = "it changed while it was being saved"
	leftDamaged    = "it is damaged"
	leftGone       = "its file is gone"
	leftLongName   = "its path is too long"
	leftNoTime     = "there was no time left to save it"
	leftFailed     = "saving it failed each time, as when memory runs out"
	leftSlow       = "saving it takes too long"
)

// LeftOutFile is one chat file that a stop could not save. Everything but the
// reason can be the agent's own text.
type LeftOutFile struct {
	// Chat is the conversation's ID, when the path has one.
	Chat string `json:"chat,omitempty"`
	// Title is how the conversation began: its first prompt, cut short.
	Title  string `json:"title,omitempty"`
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason"`
}

// LeftOut are the chat files that a stop could not save: how many, and the first
// maxLeftOut of them.
type LeftOut struct {
	Count  int           `json:"count"`
	Listed []LeftOutFile `json:"listed,omitempty"`
}

const maxLeftOut = 20

// rowsExt is the extension of a file of rows.
const rowsExt = ".jsonl"

// Names reports whether l lists the file at path.
func (l *LeftOut) Names(file string) bool {
	return l != nil && slices.ContainsFunc(l.Listed, func(f LeftOutFile) bool { return f.Path == file })
}

// unopened describes the chat thread, which was open and can't be opened: its
// transcript left out, gone, or kept but unreadable, as when it could not be read.
func unopened(thread string, files []chatFile, left *LeftOut, unreadable bool) *LeftOutFile {
	for _, f := range left.Listed {
		if f.Chat == thread && (chatFile{path: f.Path}).row() {
			return &f
		}
	}
	kept := LeftOutFile{Chat: thread, Reason: leftGone}
	damaged := leftDamaged
	if unreadable {
		damaged = leftUnreadable
	}
	var newest time.Time
	for _, f := range files {
		if f.chat == thread && f.row() && !f.written.Before(newest) {
			newest = f.written
			kept.Path, kept.Bytes, kept.Reason = harness.Printable(f.path, maxPath), f.size, damaged
		}
	}
	return &kept
}

// nameIn reads the title of the conversation that l belongs to.
func (l *LeftOutFile) nameIn(home fs.FS, chats harness.Chats) {
	if l.Chat == "" || path.Ext(l.Path) != rowsExt {
		return
	}
	if info, err := fs.Lstat(home, l.Path); err != nil || !info.Mode().IsRegular() {
		return
	}
	if file, err := home.Open(l.Path); err == nil {
		l.Title = chats.Title(file)
		_ = file.Close()
	}
}

// row reports a file that holds a conversation's rows, not one beside it.
func (f chatFile) row() bool {
	return path.Ext(f.path) == rowsExt && !strings.Contains(f.path, "/subagents/")
}

func (l *LeftOut) add(f chatFile, reason string) {
	l.Count++
	if len(l.Listed) < maxLeftOut {
		l.Listed = append(l.Listed, LeftOutFile{Chat: f.chat, Path: harness.Printable(f.path, maxPath), Bytes: f.size, Reason: reason})
	}
}

// chatFile is one file of a conversation. size is what is saved of it.
type chatFile struct {
	path, chat, part string
	size             int64
	written          time.Time
	info             os.FileInfo
	open             func() (io.ReadCloser, error)
}

// ChatChanged is a chat file that could not be read again after the archive said
// that it holds it. The next capture leaves it out (Contents.Skip).
type ChatChanged struct {
	Path string
	Err  error
}

func (c *ChatChanged) Error() string {
	return fmt.Sprintf("checkpoint: chat file %q: %v", c.Path, c.Err)
}
func (c *ChatChanged) Unwrap() error { return c.Err }

// readChats lists the chat files of a native home, whose writers have stopped, the
// ones of the conversation open first and then those written last. One that can't be
// read, has more than room bytes or is not reached before look ends is left out and
// named.
func readChats(look context.Context, home fs.FS, c Contents, chats harness.Chats, room int64, left *LeftOut) ([]chatFile, error) {
	files, err := listChats(look, home, c, chats, maxChatEntries, left)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(files, func(a, b chatFile) int {
		if open := c.Open.ThreadID; open != "" && (a.chat == open) != (b.chat == open) {
			if a.chat == open {
				return -1
			}
			return 1
		}
		return b.written.Compare(a.written)
	})
	kept := files[:0]
	for _, f := range files {
		reason := ""
		switch {
		case look.Err() != nil:
			reason = leftNoTime
		case c.WithoutAll != "" || c.OnlyOpen != "" && f.chat != c.Open.ThreadID:
			reason = cmp.Or(c.WithoutAll, c.OnlyOpen)
		case f.size > room:
			reason = leftTooLarge
		default:
			reason = f.measure(look, home, len(c.Skip) > 0)
		}
		if reason != "" {
			left.add(f, reason)
		} else if f.size > 0 {
			kept = append(kept, f)
		}
	}
	return kept, nil
}

// listChats finds the chat files among the first most names, without opening one.
func listChats(look context.Context, home fs.FS, c Contents, chats harness.Chats, most int, left *LeftOut) ([]chatFile, error) {
	var files []chatFile
	entries := 0
	for _, top := range chats.Roots {
		err := fs.WalkDir(home, top, func(name string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if look.Err() != nil {
				left.add(chatFile{path: name}, leftNoTime)
				return fs.SkipAll
			}
			if entries++; entries > most {
				left.add(chatFile{path: name}, leftTooMany)
				return fs.SkipAll
			}
			if err != nil {
				left.add(chatFile{path: name}, leftUnreadable)
				if entry == nil || entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			f := chatFile{path: name}
			reason, ok := f.find(home, chats, c.Skip)
			if !ok {
				return nil
			}
			if reason != "" {
				left.add(f, reason)
			} else if f.size > 0 {
				files = append(files, f)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// find fills in what f's path and entry say. It reports false for a file that is no
// chat's, and a reason for one that can't be saved.
func (f *chatFile) find(home fs.FS, chats harness.Chats, skip []string) (string, bool) {
	var ok bool
	if f.chat, f.part, ok = chats.Chat(f.path); !ok {
		// A name that only its characters or its length rule out is a chat's all the same.
		name := portable(f.path)
		if f.chat, ok = chats.LongChat(name); ok {
			return leftLongName, true
		}
		_, _, ok = chats.Chat(name)
		return leftName, ok
	}
	info, err := fs.Lstat(home, f.path)
	switch {
	case err != nil:
		return leftUnreadable, true
	case !info.Mode().IsRegular():
		return leftNotRegular, true
	}
	f.info, f.size, f.written = info, info.Size(), info.ModTime()
	if slices.Contains(skip, f.path) {
		return leftChanged, true
	}
	return "", true
}

// measure decides how much of f is saved, and says why when nothing is.
func (f *chatFile) measure(look context.Context, home fs.FS, whole bool) string {
	name, info := f.path, f.info
	file, err := home.Open(name)
	if err != nil {
		return leftUnreadable
	}
	defer func() { _ = file.Close() }()
	if whole {
		if _, err = io.Copy(io.Discard, timed{look, file}); err != nil && look.Err() == nil {
			return leftUnreadable
		}
	}
	if path.Ext(name) == rowsExt {
		at, ok := file.(io.ReaderAt)
		if !ok {
			return leftUnreadable
		}
		whole, err := wholeRows(look, at, f.size)
		switch {
		case look.Err() != nil:
			return leftNoTime
		case err != nil:
			return leftUnreadable
		case whole == 0:
			return leftNoRow
		}
		f.size = whole
	}
	f.open = func() (io.ReadCloser, error) {
		again, err := home.Open(name)
		if err != nil {
			return nil, err
		}
		if now, err := again.Stat(); err != nil || !os.SameFile(now, info) || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
			_ = again.Close()
			return nil, errors.Join(errors.New(leftChanged), err)
		}
		return again, nil
	}
	return ""
}

// wholeRows is how much of a journal of size bytes its writer finished. Every
// client appends one row a line, so a last line without its end was cut short, and
// the client would append its next row to it.
func wholeRows(look context.Context, file io.ReaderAt, size int64) (int64, error) {
	block := make([]byte, 64<<10)
	for end := size; end > 0; {
		if err := look.Err(); err != nil {
			return 0, err
		}
		start := max(0, end-int64(len(block)))
		piece := block[:end-start]
		if _, err := file.ReadAt(piece, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if i := bytes.LastIndexByte(piece, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// inOrder is every chat, open first and then the one written last.
func inOrder(last map[string]time.Time, open string) []string {
	order := make([]string, 0, len(last))
	for chat := range last {
		order = append(order, chat)
	}
	slices.SortFunc(order, func(a, b string) int {
		if (a == open) != (b == open) {
			if a == open {
				return -1
			}
			return 1
		}
		if c := last[b].Compare(last[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return order
}

// choose puts the chats in the order they are saved, the one to open first and
// then the one used last, and leaves out those that don't fit in room or that it has
// no time for. A chat takes the ones it continues along.
func choose(look context.Context, files []chatFile, chats harness.Chats, open string, room int64, left *LeftOut) []chatFile {
	byChat, parts, total := map[string][]chatFile{}, map[string]string{}, int64(0)
	last := map[string]time.Time{}
	for _, f := range files {
		byChat[f.chat] = append(byChat[f.chat], f)
		parts[cmp.Or(f.part, f.chat)] = f.chat
		// Each has at most the room of a volume, and there are too few to overflow.
		total += f.size
		if at, known := last[f.chat]; !known || f.written.After(at) {
			last[f.chat] = f.written
		}
	}
	order := inOrder(last, open)
	fits := total <= room && len(files) <= maxChatFiles
	taken, chosen := map[string]bool{}, make([]chatFile, 0, len(files))
	// bases remembers what each chat goes on from, as its first row says.
	bases := map[string][]string{}
	basesOf := func(chat string) []string {
		known, ok := bases[chat]
		if !ok {
			for _, f := range byChat[chat] {
				if base := parts[chats.Continues(firstRow(f))]; base != "" && base != chat {
					known = append(known, base)
				}
			}
			bases[chat] = known
		}
		return known
	}
	for _, chat := range order {
		if taken[chat] {
			continue
		}
		need, seen := []string{chat}, map[string]bool{chat: true}
		for i := 0; !fits && i < len(need) && chats.Continues != nil && look.Err() == nil; i++ {
			for _, base := range basesOf(need[i]) {
				// What was taken has its own bases.
				if !seen[base] && !taken[base] {
					seen[base] = true
					need = append(need, base)
				}
			}
		}
		size, count := int64(0), len(chosen)
		for _, one := range need {
			for _, f := range byChat[one] {
				size, count = size+f.size, count+1
			}
		}
		reason := ""
		switch {
		case !fits && look.Err() != nil:
			reason = leftNoTime
		case size > room:
			reason = leftTooLarge
		case count > maxChatFiles:
			reason = leftTooMany
		}
		if reason != "" {
			whole := chatFile{chat: chat, path: byChat[chat][0].path}
			for _, f := range byChat[chat] {
				whole.size += f.size
				if f.row() {
					whole.path = f.path
				}
			}
			left.add(whole, reason)
			continue
		}
		room -= size
		for _, one := range need {
			taken[one] = true
			own := byChat[one]
			slices.SortFunc(own, func(a, b chatFile) int { return strings.Compare(a.path, b.path) })
			chosen = append(chosen, own...)
		}
	}
	return chosen
}

func firstRow(f chatFile) []byte {
	file, err := f.open()
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	row, err := bufio.NewReader(io.LimitReader(file, maxFirstRow)).ReadBytes('\n')
	if err != nil {
		return nil
	}
	return row
}

// portable replaces the characters that a saved chat file's name can't have.
func portable(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '\\' || r == utf8.RuneError || !unicode.IsGraphic(r) {
			return '_'
		}
		return r
	}, name)
}
