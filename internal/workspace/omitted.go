package workspace

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Bounds of the list a stop's capture keeps of the entries it left out. The
// count covers every entry; only the first entries, by path, are listed, and
// a listed path longer than maxOmittedPathBytes is cut short and ends in
// omittedPathCut.
const (
	maxOmittedListed      = 20
	maxOmittedPathBytes   = 200
	maxOmittedReasonBytes = 160
	omittedPathCut        = "..."
)

// Why a stop's capture leaves a working-tree entry out. Each completes "PATH
// is unsupported: ". Restore reads the reason as text, never as a rule.
const (
	reasonLink          = "a symbolic link"
	reasonLinkKept      = "a symbolic link, which Git's history keeps: git checkout brings it back"
	reasonNested        = "a nested Git repository"
	reasonInNested      = "inside a nested Git repository"
	reasonBelowLink     = "below a symbolic link"
	reasonSpecial       = "not a regular file"
	reasonPermissions   = "setuid, setgid or sticky permissions"
	reasonMount         = "on another filesystem or a reparse point"
	reasonName          = "a name a checkpoint cannot restore on every platform"
	reasonAlias         = "a name that differs only in case from another path"
	reasonSelection     = "a selected ignored file that is no longer an ignored regular file"
	reasonExclude       = "longer than 1 MiB"
	reasonTooLarge      = "too large for the space a saved session has"
	reasonTooMany       = "more files than a saved session can list"
	reasonNoRoom        = "there is no room for it beside the files and the chats"
	reasonPacked        = "the saved file has no room left for it: maxCheckpointBytes bounds its size"
	reasonUnlisted      = "its untracked files, which are too many for Git to list; the tracked files are saved"
	reasonNoTime        = "there was no time left to look at it"
	reasonUnreadable    = "it can't be read"
	reasonChanged       = "it changed or could not be read while it was being saved"
	reasonIndex         = "what was staged; the files are saved as they are"
	reasonTrackedUnread = "which files Git tracked, as its index can't be read: those that .gitignore matches are left out"
	reasonUnfinished    = "an unfinished merge, rebase or the like; the files and commits are saved as they are, and it has to be started again"
	reasonSetAside      = "changes that Git set aside for an unfinished rebase or merge; nothing but that operation knows them"
	reasonWorktree      = "another Git worktree, whose files aren't saved; commit them to a branch to keep them"
	reasonStash         = "the earlier stashes; only the newest one is saved"
	reasonNoWorkspace   = "the workspace is gone"
	reasonNoFiles       = "the workspace can't be saved: "
	reasonClosed        = "a directory that can't be listed"
	// reasonModeNotKept names a directory the agent closed to its own user: its
	// files are saved, and a resume gives it the owner's 0700.
	reasonModeNotKept = "its files are saved, but not its mode, %03o: a resume gives it 700"
	reasonHistory     = "Git's history can't be saved, only the files: "
	// reasonTooLong ends reasonHistory for a history that takes too long to read.
	reasonTooLong = "it takes too long"
)

// Omission is one working-tree entry a stop's capture left out, and why.
// Path is untrusted text from the workspace: print it quoted.
type Omission struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Omissions are the entries a stop's capture left out of its checkpoint:
// Count of them, and the first of them by path in Listed, at most
// maxOmittedListed.
type Omissions struct {
	Count  int        `json:"count"`
	Listed []Omission `json:"listed,omitempty"`
	// onlyLost leaves out of the list what Git's history still has, and what there was no
	// time to look at.
	onlyLost bool
}

// refusal is a working-tree entry that capture refuses for its own content,
// such as a symbolic link or a nested repository, or because it can't be read. A
// stopped visit's leaves the entry out and records it. Every other error, such as a
// Git failure, is none of the entry's.
type refusal struct {
	path   string
	reason string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("workspace: %q is unsupported: %s", r.path, r.reason)
}

// Is reports a file that is too large as ErrByteLimit.
func (r *refusal) Is(target error) bool {
	return target == ErrByteLimit && strings.HasPrefix(r.reason, reasonTooLarge)
}

// leaveOut records err's entry in o and returns nil when err is a refusal
// and o collects them; otherwise it returns err.
func (o *Omissions) leaveOut(err error) error {
	var r *refusal
	if o == nil || !errors.As(err, &r) {
		return err
	}
	if o.onlyLost && (r.reason == reasonLinkKept || r.reason == reasonNoTime) {
		return nil
	}
	o.Count++
	if len(o.Listed) < maxOmittedListed {
		o.Listed = append(o.Listed, omission(r.path, r.reason))
	}
	return nil
}

// withoutHistory gives the reasons that counted on Git's history, which is left out
// after all, what is true without it.
func (o *Omissions) withoutHistory() {
	o.Listed = slices.DeleteFunc(o.Listed, func(l Omission) bool {
		// The history's entry says that the commits and the stash are gone with it.
		gone := l.Reason == reasonUnfinished || l.Reason == reasonStash
		if gone {
			o.Count--
		}
		return gone
	})
	for i := range o.Listed {
		if o.Listed[i].Reason == reasonLinkKept {
			o.Listed[i].Reason = reasonLink
		}
	}
}

// first records an entry ahead of the others, so that it is always listed.
func (o *Omissions) first(path, reason string) {
	o.Count++
	o.Listed = append([]Omission{omission(path, reason)}, o.Listed[:min(len(o.Listed), maxOmittedListed-1)]...)
}

func omission(p, reason string) Omission {
	if len(p) > maxOmittedPathBytes {
		p = p[:maxOmittedPathBytes-len(omittedPathCut)] + omittedPathCut
	}
	// A run of invalid bytes becomes one "?", so the path stays within its bound and
	// is never empty.
	return Omission{Path: strings.Map(graphic, strings.ToValidUTF8(p, "?")), Reason: reason}
}

// graphic replaces a character that could change a person's terminal.
func graphic(r rune) rune {
	if !unicode.IsGraphic(r) {
		return '?'
	}
	return r
}

// Valid checks a list against the bounds that a capture keeps.
func (o *Omissions) Valid() bool {
	if o == nil {
		return true
	}
	if o.Count < 1 || len(o.Listed) > min(o.Count, maxOmittedListed) {
		return false
	}
	for _, e := range o.Listed {
		if e.Path == "" || len(e.Path) > maxOmittedPathBytes || !utf8.ValidString(e.Path) || strings.Map(graphic, e.Path) != e.Path ||
			e.Reason == "" || len(e.Reason) > maxOmittedReasonBytes || !utf8.ValidString(e.Reason) || strings.Map(graphic, e.Reason) != e.Reason {
			return false
		}
	}
	return true
}
