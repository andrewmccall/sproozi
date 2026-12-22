package checkpoint

import (
	"context"
	"io"
	"path"

	"github.com/andrewmccall/sproozi/internal/harness"
)

// chatRules decide which chat files a saved session holds. Write asks them before it
// takes a file, and a Reader before it passes one on, so that a stop never saves what
// a resume refuses.
type chatRules struct {
	chats          harness.Chats
	files, parents map[string]bool
}

func newChatRules(chats harness.Chats) *chatRules {
	return &chatRules{chats: chats, files: map[string]bool{}, parents: map[string]bool{}}
}

// accept takes the file name of size bytes when at most room are left, or says why it
// can't. Names that differ only in case are two files, as they are for the agent.
func (r *chatRules) accept(name string, size, room int64) string {
	_, _, ok := r.chats.Chat(name)
	switch {
	case !ok || r.files[name] || r.parents[name]:
		return leftName
	case size < 0 || size > room:
		return leftTooLarge
	case len(r.files) == maxChatFiles:
		return leftTooMany
	}
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if r.files[parent] {
			return leftName
		}
	}
	for parent := path.Dir(name); parent != "." && !r.parents[parent]; parent = path.Dir(parent) {
		r.parents[parent] = true
	}
	r.files[name] = true
	return ""
}

const (
	maxTurn = 200
	maxPath = 200
)

// check checks what the first entry says by itself. Write never writes one that it
// refuses, as a Reader does.
func (s *Summary) check() error {
	if s.Bytes <= 0 || s.Room < s.Bytes || s.ThreadID != "" && (s.Harness == "" || !chatUUID.MatchString(s.ThreadID)) ||
		!harness.IsPrintable(s.TurnID, maxTurn) || len(s.FinalText) > maxFinalText || !s.Omitted.Valid() || !s.LeftOut.valid() ||
		s.Unopened != nil && (s.ThreadID != "" || !s.Unopened.valid()) {
		return invalid("its summary is inconsistent")
	}
	return nil
}

func (l *LeftOut) valid() bool {
	if l == nil {
		return true
	}
	if l.Count < 1 || len(l.Listed) > min(l.Count, maxLeftOut) {
		return false
	}
	for i := range l.Listed {
		if !l.Listed[i].valid() {
			return false
		}
	}
	return true
}

func (f *LeftOutFile) valid() bool {
	return harness.IsPrintable(f.Chat, maxPath) && harness.IsPrintable(f.Title, maxPath) && harness.IsPrintable(f.Path, maxPath) &&
		f.Bytes >= 0 && f.Reason != "" && harness.IsPrintable(f.Reason, maxPath)
}

// timed is a reader that ends with ctx: what an agent left can be of any length.
type timed struct {
	ctx context.Context
	io.Reader
}

func (t timed) Read(data []byte) (int, error) {
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	return t.Reader.Read(data)
}
