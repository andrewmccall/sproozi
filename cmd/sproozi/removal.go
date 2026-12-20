package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/work"
)

// yesFlag is rm's flag that skips its question, and the answer to it.
const yesFlag = "yes"

// anywayFlag is the flag of stop and move to save a session without what can't be saved.
const anywayFlag = "anyway"

// copyOutDoc shows how to copy a session's commits and files into the user's
// own repository.
var copyOutDoc = docURL("docs/guides/local-sessions.md") + "#copy-a-sessions-work-into-your-repository"

// asksBeforeRemoval reports an rm that a person at the terminal can still
// answer no to. Scripts are never asked: --yes, --json or no terminal.
func (q *options) asksBeforeRemoval() bool {
	return q.action() == cmdRemove && !q.yes && q.interactive()
}

// confirmLocalRemoval asks before rm deletes a session of this machine whose
// stop kept work. One that never kept any resumes from the workspace it
// started with, and nothing can resume a cancelled one, so neither has work
// to copy out first. rm reads the status too, so one that fails ends it here.
func (q *options) confirmLocalRemoval(ctx context.Context) error {
	if !q.asksBeforeRemoval() {
		return nil
	}
	response, err := home.Call(ctx, q.socket, home.Request{Action: home.ActionStatus, ID: q.id})
	if err != nil {
		return q.homeError(err)
	}
	if s := response.Status; s != nil && s.Phase == string(home.PhaseDamaged) {
		_, _ = fmt.Fprintf(plainStderr(), "Session %s is damaged: %s\nSproozi can't continue it. Deleting it stops "+
			"anything it still runs on this machine and loses the commits, files and conversation it kept.\n",
			shortID(q.id), s.Problem)
		if s.ClusterUnknown {
			_, _ = fmt.Fprintln(plainStderr(), clusterUnknownText(s.ExecutionID))
		}
		q.confirmed = s.Verdict()
		return q.askRemoval(ctx)
	}
	if s := response.Status; s == nil || s.CheckpointInfo == nil || !keptPhase(s.Phase) {
		return nil
	}
	return q.confirmRemoval(ctx, "")
}

// confirmRemoteRemoval is confirmLocalRemoval for a cluster's session, which
// is copied out on the machine that pulls it. A pulled one is the cluster's
// leftover record: its work is on that machine. A session of a revoked
// project hides its state but can be removed, so rm asks.
func (q *options) confirmRemoteRemoval(ctx context.Context, target remoteTarget) error {
	if !q.asksBeforeRemoval() {
		return nil
	}
	v, err := target.Client.Info(ctx, q.id)
	if remote, ok := errors.AsType[*profile.RemoteError](err); err != nil && (!ok || remote.Code != profile.CodeDenied) {
		return err
	}
	if err == nil && (v.CheckpointDigest == "" || !keptPhase(string(v.Phase))) {
		return nil
	}
	return q.confirmRemoval(ctx, fmt.Sprintf("bring the session here with \"%s\", then ", q.pullCommand(q.id)))
}

// keptPhase reports a stopped session that resume continues.
func keptPhase(phase string) bool {
	return phase == string(work.PhaseRetained) || phase == string(work.PhaseFailed)
}

// confirmRemoval says what rm would delete and how to copy it out, with any
// step that comes first, and asks.
func (q *options) confirmRemoval(ctx context.Context, first string) error {
	_, _ = fmt.Fprintf(plainStderr(), "The commits and files of session %s may exist nowhere else, and deleting them "+
		"cannot be undone.\nTo copy them into your repository first, %ssee\n  %s\n",
		shortID(q.id), first, copyOutDoc)
	return q.askRemoval(ctx)
}

// askRemoval returns an error unless the person answers yes.
func (q *options) askRemoval(ctx context.Context) error {
	_, _ = fmt.Fprintf(plainStderr(), "Delete session %s? [y/N] ", shortID(q.id))
	answer, err := interruptible(ctx, func() (string, error) { return bufio.NewReader(os.Stdin).ReadString('\n') })
	if err != nil {
		// End the question's line, which Ctrl-C or Ctrl-D left open.
		_, _ = fmt.Fprintln(plainStderr())
	}
	if slices.Contains([]string{"y", yesFlag}, strings.ToLower(strings.TrimSpace(answer))) {
		return nil
	}
	return errors.New("session " + q.id + " was not deleted")
}
