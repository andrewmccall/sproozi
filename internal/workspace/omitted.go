package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/andrewmccall/sproozi/internal/privatefs"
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
// such as a symbolic link or a nested repository. Capture fails on it;
// CaptureStopped leaves the entry out and records it. Every other error,
// such as an unreadable root, a Git failure or a byte limit, fails both.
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
		p := r.path
		if len(p) > maxOmittedPathBytes {
			p = p[:maxOmittedPathBytes-len(omittedPathCut)] + omittedPathCut
		}
		// A run of invalid bytes becomes one "?", so the path stays within
		// its bound and is never empty.
		o.Listed = append(o.Listed, Omission{Path: strings.ToValidUTF8(p, "?"), Reason: r.reason})
	}
	return nil
}

// CaptureStopped is Capture for a stopped visit's workspace. Instead of
// failing on a working-tree entry it refuses for its own content, it leaves
// the entry out, so a restore lacks it, and records it in the archive, which
// Omitted reads. Nothing Capture refuses is stored. Every other refusal,
// including a byte or entry limit on the whole archive and anything in Git's
// history or index, fails as Capture does.
//
// It copies Git's objects to the first of scratch with room for them, and fails
// with ErrNoRoom when none has it. Without any it uses the system's temporary
// directory.
func CaptureStopped(ctx context.Context, root string, selectedIgnored []string, maxBytes int64, scratch ...string) ([]byte, error) {
	if len(scratch) == 0 {
		return capture(ctx, root, selectedIgnored, "", "", maxBytes, &Omissions{})
	}
	for {
		dir, err := ScratchFor(root, maxBytes, scratch)
		if err != nil {
			return nil, err
		}
		data, err := capture(ctx, root, selectedIgnored, "", dir, maxBytes, &Omissions{})
		if !outOfRoom(err) {
			return data, err
		}
		// Something else filled it meanwhile: go on with the next.
		if scratch = scratch[slices.Index(scratch, dir)+1:]; len(scratch) == 0 {
			return nil, fmt.Errorf("%w: %w", ErrNoRoom, err)
		}
	}
}

// MeasureStopped is about how many bytes CaptureStopped would save. It copies no
// Git objects, so it needs no room for them. It counts objects that a capture
// leaves out because nothing refers to them, so it gives them apart from files,
// the working files, which are exact.
func MeasureStopped(ctx context.Context, root string, selectedIgnored []string, maxBytes int64) (objects, files int64, err error) {
	if err := ValidateIgnoredPaths(selectedIgnored); err != nil {
		return 0, 0, err
	}
	scratch, err := privatefs.TempDir("", scratchPrefix+"measure-")
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	g, repo := gitRunner{home: scratch, limit: maxBytes}, filepath.Join(scratch, "repo")
	if err = os.Mkdir(repo, 0o700); err != nil {
		return 0, 0, err
	}
	if _, err = g.run(ctx, repo, "init", "--quiet", "--template="); err != nil {
		return 0, 0, err
	}
	objects, err = copyGit(root, repo, maxBytes, false)
	if err != nil {
		return 0, 0, err
	}
	run := func(a ...string) ([]byte, error) {
		return g.run(ctx, scratch, append([]string{"--git-dir=" + filepath.Join(repo, ".git"), "--work-tree=" + root}, a...)...)
	}
	_, _, files, err = captureWorkingFiles(run, root, selectedIgnored, maxBytes, &Omissions{})
	return objects, files, err
}

// Omitted reads the entries a stop's capture left out of a validated
// archive; it is empty for one that left nothing out.
func Omitted(data []byte, maxBytes int64) (Omissions, error) {
	m, _, _, err := decode(data, maxBytes)
	if err != nil || m.Omitted == nil {
		return Omissions{}, err
	}
	return *m.Omitted, nil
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
