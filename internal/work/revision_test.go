package work

import (
	"path/filepath"
	"testing"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/testutil"

	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil/savedsession"
	"github.com/google/uuid"
)

func TestFreshNativeWorkStartsAtRecordedCommitAndKeepsSourceReceipt(t *testing.T) {
	t.Parallel()
	c, p := projectFixture(t)
	o, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Close() }()
	v, err := submitRetained(t, o, CallerHome, projectRequest("sproozi-dev"))
	if err != nil {
		t.Fatal(err)
	}
	source := waitPhase(t, o, v.ID, phaseRetained)
	if source.CheckpointInfo == nil || source.CheckpointInfo.Workspace.Revision == "" {
		t.Fatalf("Missing recorded Git revision: %#v", source)
	}
	q := projectRequest("sproozi-dev")
	q.WorkspaceFrom = &RevisionSource{SessionID: source.ID, Digest: source.CheckpointDigest,
		Revision: source.CheckpointInfo.Workspace.Revision}
	fresh, err := o.Submit(t.Context(), q)
	if err != nil || fresh.ID == source.ID || fresh.ExecutionID == source.ExecutionID {
		t.Fatalf("Fresh workspace reused old execution: %#v %v", fresh, err)
	}
	waitPhase(t, o, fresh.ID, phaseRetained)
	r, err := o.read(fresh.ID)
	if err != nil || r.First.ThreadID != "" || r.First.CheckpointDigest != "" {
		t.Fatalf("Workspace source became native resume: %#v %v", r.First, err)
	}
	data, err := c.Coordinator.Workspace(fresh.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(testutil.PrivateDir(t), "checkout")
	if target, err = savedsession.Restore(t.Context(), data, target, testLimit); err != nil {
		t.Fatal(err)
	}
	meta, err := checkpoint.Inspect(data, testLimit)
	info := meta.Workspace
	if err != nil || info.Revision != source.CheckpointInfo.Workspace.Revision {
		t.Fatalf("Fresh native input changed the recorded commit: %#v %v", info, err)
	}
	exported, err := o.BeginExport(t.Context(), source.ID, uuid.NewString())
	if err != nil || exported.Project != "sproozi-dev" || exported.CheckpointInfo.Workspace.Revision != info.Revision ||
		exported.Stopped.Receipt.Usage["model.inference"].Units != 7 {
		t.Fatalf("Source provenance/receipt changed: %#v %v", exported, err)
	}
	q.RequestID = uuid.NewString()
	q.WorkspaceFrom.Digest = "wrong-digest"
	if _, err = submitRetained(t, o, CallerHome, q); err == nil || OutcomeCode(err) != profile.CodeInvalid {
		t.Fatal("Unbound checkpoint selected a fresh execution")
	}
	q.WorkspaceFrom.Digest = source.CheckpointDigest
	q.WorkspaceFrom.Revision = "main"
	if _, err = submitRetained(t, o, CallerHome, q); err == nil || OutcomeCode(err) != profile.CodeInvalid {
		t.Fatal("A moving ref selected an exact recorded revision")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.initial != 2 {
		t.Fatal("Rejected source selectors prepared another writer")
	}
}
