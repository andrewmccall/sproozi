package workspace

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Bounds of the list a stop's capture keeps of the entries it left out. The
// count covers every entry; only the first entries, by path, are listed, and
// a listed path longer than maxOmittedPathBytes is cut short and ends in
// omittedPathCut.
const (
	maxOmittedListed      = 20
	maxOmittedPathBytes   = 200
	maxOmittedReasonBytes = 80
	omittedPathCut        = "..."
)

// Why a stop's capture leaves a working-tree entry out. Each completes "PATH
// is unsupported: ". Restore reads the reason as text, never as a rule.
const (
	reasonLink        = "a symbolic link"
	reasonNested      = "a nested Git repository"
	reasonInNested    = "inside a nested Git repository"
	reasonBelowLink   = "below a symbolic link"
	reasonSpecial     = "not a regular file"
	reasonPermissions = "setuid, setgid or sticky permissions"
	reasonMount       = "on another filesystem or a reparse point"
	reasonName        = "a name a checkpoint cannot restore on every platform"
	reasonAlias       = "a name that differs only in case from another path"
	reasonSelection   = "a selected ignored file that is no longer an ignored regular file"
	reasonExclude     = "longer than 1 MiB"
	reasonTooLarge    = "too large for the space a saved session has"
	reasonIndex       = "what was staged, as in an unfinished merge; the files are saved as they are"
	reasonHistory     = "Git's history can't be saved, only the files: "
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
}

// refusal is a working-tree entry that capture refuses for its own content,
// such as a symbolic link or a nested repository. A stopped visit's leaves the
// entry out and records it. Every other error, such as an unreadable root, a Git
// failure or a byte limit, fails any capture.
type refusal struct {
	path   string
	reason string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("workspace: %q is unsupported: %s", r.path, r.reason)
}

// leaveOut records err's entry in o and returns nil when err is a refusal
// and o collects them; otherwise it returns err.
func (o *Omissions) leaveOut(err error) error {
	var r *refusal
	if o == nil || !errors.As(err, &r) {
		return err
	}
	o.Count++
	if len(o.Listed) < maxOmittedListed {
		o.Listed = append(o.Listed, omission(r.path, r.reason))
	}
	return nil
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
	return Omission{Path: strings.ToValidUTF8(p, "?"), Reason: reason}
}

// validOmissions checks a manifest's list against the bounds capture keeps.
func validOmissions(o *Omissions) bool {
	if o == nil {
		return true
	}
	if o.Count < 1 || o.Count > maxEntries || len(o.Listed) > min(o.Count, maxOmittedListed) {
		return false
	}
	for _, e := range o.Listed {
		if e.Path == "" || len(e.Path) > maxOmittedPathBytes || !utf8.ValidString(e.Path) ||
			e.Reason == "" || len(e.Reason) > maxOmittedReasonBytes || !utf8.ValidString(e.Reason) {
			return false
		}
	}
	return true
}
