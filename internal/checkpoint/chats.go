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
	leftTooMany    = "the session has too many chat files"
	leftNotRegular = "it is not a regular file"
	leftUnreadable = "it could not be read"
	leftNoRow      = "it has no complete row"
	leftName       = "its name is not one that can be restored"
	leftChanged    = "it changed while it was being saved"
	leftDamaged    = "it is damaged"
	leftGone       = "its file is gone"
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

// Names reports whether l lists the file at path.
func (l *LeftOut) Names(path string) bool {
	return l != nil && slices.ContainsFunc(l.Listed, func(f LeftOutFile) bool { return f.Path == path })
}

// unopened describes the conversation thread, which was open and can't be opened.
func unopened(thread string, files []chatFile, left *LeftOut) *LeftOutFile {
	for _, f := range left.Listed {
		if f.Chat == thread {
			return &f
		}
	}
	kept := LeftOutFile{Chat: thread, Reason: leftGone}
	var newest time.Time
	for _, f := range files {
		if f.chat == thread && f.row() && !f.written.Before(newest) {
			newest = f.written
			kept.Path, kept.Bytes, kept.Reason = harness.Printable(f.path, 200), f.size, leftDamaged
		}
	}
	return &kept
}

// nameIn reads the title of the conversation that l belongs to.
func (l *LeftOutFile) nameIn(home *os.Root, chats harness.Chats) {
	if l.Chat == "" || path.Ext(l.Path) != ".jsonl" {
		return
	}
	if info, err := home.Lstat(l.Path); err != nil || !info.Mode().IsRegular() {
		return
	}
	if file, err := home.Open(l.Path); err == nil {
		l.Title = chats.Title(file)
		_ = file.Close()
	}
}

// row reports a file that holds a conversation's rows, not one beside it.
func (f chatFile) row() bool {
	return path.Ext(f.path) == ".jsonl" && !strings.Contains(f.path, "/subagents/")
}

func (l *LeftOut) add(f chatFile, reason string) {
	l.Count++
	if len(l.Listed) < maxLeftOut {
		l.Listed = append(l.Listed, LeftOutFile{Chat: f.chat, Path: harness.Printable(f.path, 200), Bytes: f.size, Reason: reason})
	}
}

// chatFile is one file of a conversation. size is what is saved of it.
type chatFile struct {
	path, chat, part string
	size             int64
	written          time.Time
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

// readChats lists the chat files of a native home, whose writers have stopped. One
// that can't be read is left out and named.
func readChats(ctx context.Context, home *os.Root, chats harness.Chats, skip []string, left *LeftOut) ([]chatFile, error) {
	var files []chatFile
	entries := 0
	for _, top := range chats.Roots {
		err := fs.WalkDir(home.FS(), top, func(name string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if entries++; entries > maxChatEntries {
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
			file, reason := readChat(home, chats, name, skip)
			switch {
			case reason != "":
				left.add(file, reason)
			case file.size > 0:
				files = append(files, file)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// readChat measures one file of a native home. It has no size when it is no chat
// file, and a reason when it is one that can't be saved.
func readChat(home *os.Root, chats harness.Chats, name string, skip []string) (chatFile, string) {
	chat, part, ok := chats.Chat(name)
	if !ok {
		// A name that only its characters rule out is a chat's all the same.
		if _, _, clean := chats.Chat(portable(name)); clean {
			return chatFile{path: name}, leftName
		}
		return chatFile{}, ""
	}
	f := chatFile{path: name, chat: chat, part: part}
	info, err := home.Lstat(name)
	switch {
	case err != nil:
		return f, leftUnreadable
	case !info.Mode().IsRegular():
		return f, leftNotRegular
	}
	f.size, f.written = info.Size(), info.ModTime()
	if slices.Contains(skip, name) {
		return f, leftChanged
	}
	if f.size == 0 {
		return f, ""
	}
	file, err := home.Open(name)
	if err != nil {
		return f, leftUnreadable
	}
	defer func() { _ = file.Close() }()
	if path.Ext(name) == ".jsonl" {
		whole, err := wholeRows(file, f.size)
		if err != nil {
			return f, leftUnreadable
		}
		if whole == 0 {
			return f, leftNoRow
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
	return f, ""
}

// wholeRows is how much of a journal of size bytes its writer finished. Every
// client appends one row a line, so a last line without its end was cut short, and
// the client would append its next row to it.
func wholeRows(file io.ReaderAt, size int64) (int64, error) {
	block := make([]byte, 64<<10)
	for end := size; end > 0; {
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

// choose puts the chats in the order they are saved, the one to open first and
// then the one used last, and leaves out those that don't fit in room. A chat
// takes the ones it continues along.
func choose(files []chatFile, chats harness.Chats, open string, room int64, left *LeftOut) []chatFile {
	byChat, parts, total := map[string][]chatFile{}, map[string]string{}, int64(0)
	for _, f := range files {
		byChat[f.chat] = append(byChat[f.chat], f)
		parts[cmp.Or(f.part, f.chat)] = f.chat
		total += f.size
	}
	last := func(chat string) (at time.Time) {
		for _, f := range byChat[chat] {
			if f.written.After(at) {
				at = f.written
			}
		}
		return at
	}
	order := make([]string, 0, len(byChat))
	for chat := range byChat {
		order = append(order, chat)
	}
	slices.SortFunc(order, func(a, b string) int {
		if (a == open) != (b == open) {
			if a == open {
				return -1
			}
			return 1
		}
		if c := last(b).Compare(last(a)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	fits := total <= room && len(files) <= maxChatFiles
	taken, chosen := map[string]bool{}, make([]chatFile, 0, len(files))
	for _, chat := range order {
		need := []string{chat}
		if !fits {
			need = continued(byChat, parts, chats, chat)
		}
		size, count := int64(0), len(chosen)
		for _, one := range need {
			for _, f := range byChat[one] {
				if !taken[one] {
					size, count = size+f.size, count+1
				}
			}
		}
		if size > room || count > maxChatFiles {
			reason := leftTooLarge
			if size <= room {
				reason = leftTooMany
			}
			whole := chatFile{chat: chat, path: byChat[chat][0].path}
			for _, f := range byChat[chat] {
				whole.size += f.size
				if f.row() {
					whole.path = f.path
				}
			}
			if !taken[chat] {
				left.add(whole, reason)
			}
			continue
		}
		room -= size
		for _, one := range need {
			if !taken[one] {
				taken[one] = true
				own := byChat[one]
				slices.SortFunc(own, func(a, b chatFile) int { return strings.Compare(a.path, b.path) })
				chosen = append(chosen, own...)
			}
		}
	}
	return chosen
}

// continued lists chat and the chats whose files it goes on from.
func continued(byChat map[string][]chatFile, parts map[string]string, chats harness.Chats, chat string) []string {
	need := []string{chat}
	for i := 0; i < len(need) && chats.Continues != nil; i++ {
		for _, f := range byChat[need[i]] {
			if base := parts[chats.Continues(firstRow(f))]; base != "" && !slices.Contains(need, base) {
				need = append(need, base)
			}
		}
	}
	return need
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
