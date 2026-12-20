package home

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/session/profile"
	"github.com/andrewmccall/sproozi/internal/testutil"
	"github.com/andrewmccall/sproozi/internal/work"
)

// previousOperation is the operation every machine on the previous release
// sends for a pull of session id without --operation.
func previousOperation(id string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("sproozi/pull/"+id)).String()
}

// homePrincipal accepts the one home credential every machine here shares.
type homePrincipal string

func (h homePrincipal) Authorize(_ context.Context, token string) error {
	if token != string(h) {
		return profile.ErrUnauthenticated
	}
	return nil
}

// cluster is a real executor's work catalogue behind its real HTTP handler,
// with one stopped session.
type cluster struct {
	owner  *work.Owner
	client *work.Client
	id     string
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	repo, data, digest := testWorkspace(t)
	return newClusterOf(t, testLimit, repo, data, digest)
}

// newClusterOf has the checkpoint limit given, and stops its session with data.
func newClusterOf(t *testing.T, limit int64, repo string, data []byte, digest string) *cluster {
	t.Helper()
	p := &placementFixture{rows: map[string]session.Observation{}, artifact: data, digest: digest, charge: 3}
	root := testutil.PrivateDir(t)
	coordinator, err := session.Open(filepath.Join(root, "sessions"), map[string]session.Placement{testRemote: p}, limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	s, _, _, _ := testService(t)
	o, err := work.Open(work.Config{Directory: filepath.Join(root, "work"), Principal: "owner", Harness: harness.NativeCodex,
		Placement: testRemote, InstructionDigest: s.config.Local.InstructionDigest, Allowances: s.config.Allowances,
		WorkTokenMaxDuration: time.Hour, MaxCheckpointBytes: limit, Coordinator: coordinator,
		Repositories: map[string]work.Repository{"fixture": {Snapshot: repo}}, Profiles: terminalOf{p}, Terminal: terminalOf{p}, Log: t.Output()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	token := strings.Repeat("h", 32)
	handler, err := work.NewHandler(o, strings.Repeat("t", 32), homePrincipal(token))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport, err := profile.Connect(profile.Connection{Origin: server.URL, Token: token, Roots: roots, MaxCheckpointBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{owner: o, client: work.ClientFor(transport)}
	t.Cleanup(func() { _ = c.client.Close() })
	v, err := o.Submit(t.Context(), work.Submit{RequestID: uuid.NewString(), Repository: "fixture",
		Harness: harness.NativeCodex, Executor: testRemote, Mode: work.ModeInteractive})
	if err != nil {
		t.Fatal(err)
	}
	c.id = v.ID
	c.wait(t, work.Phase(session.PhaseActive))
	if _, err = o.Stop(t.Context(), c.id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	c.wait(t, work.PhaseRetained)
	return c
}

// terminalOf is the executor's terminal and profile store; nothing attaches,
// no harness exits and no session has a profile.
type terminalOf struct{ *placementFixture }

func (terminalOf) StoreProfile(context.Context, string, []byte) error { return nil }

func (terminalOf) Exited(context.Context, session.Launch, session.Incarnation) (bool, error) {
	return false, nil
}

func (c *cluster) phase(t *testing.T) work.Phase {
	t.Helper()
	v, err := c.owner.Info(t.Context(), c.id)
	if err != nil {
		t.Fatal(err)
	}
	return v.Phase
}

func (c *cluster) wait(t *testing.T, want work.Phase) {
	t.Helper()
	for c.phase(t) != want {
		select {
		case <-t.Context().Done():
			t.Fatalf("the session is %s, want %s", c.phase(t), want)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// clusterSource is an executor whose answers name every checkpoint's size.
type clusterSource struct{ *work.Client }

func (clusterSource) CheckpointLimit(context.Context) (int64, error) {
	return 0, errors.New("asked for the limit of an executor that names sizes")
}

// wire is one machine's connection to the cluster. It loses the reply to the
// next loseBegins begins and loseClaims claims the cluster has answered.
type wire struct {
	WorkSource
	loseBegins, loseClaims int
}

var errLostReply = errors.New("connection lost before the reply")

func (w *wire) BeginExport(ctx context.Context, id, operation string) (work.Export, error) {
	e, err := w.WorkSource.BeginExport(ctx, id, operation)
	if w.loseBegins > 0 {
		w.loseBegins--
		return work.Export{}, errLostReply
	}
	return e, err
}

func (w *wire) Claim(ctx context.Context, id, operation, digest string) (work.Export, error) {
	e, err := w.WorkSource.Claim(ctx, id, operation, digest)
	if w.loseClaims > 0 {
		w.loseClaims--
		return work.Export{}, errLostReply
	}
	return e, err
}

// machine is one home installation that reaches the cluster with the shared
// home credential.
type machine struct {
	*Service
	local *placementFixture
	wire  *wire
}

func newMachine(t *testing.T, c *cluster) *machine {
	t.Helper()
	s, local, _, _ := testService(t)
	m := &machine{Service: s, local: local, wire: &wire{WorkSource: clusterSource{c.client}}}
	s.SetWorkSources(map[string]WorkSource{testRemote: m.wire})
	return m
}

// restart is the same installation's next service process.
func (m *machine) restart() {
	m.Service = &Service{config: m.config, duration: m.duration, stacks: m.stacks, placements: m.placements,
		coordinator: m.coordinator}
	m.SetWorkSources(map[string]WorkSource{testRemote: m.wire})
}

func (m *machine) pull(t *testing.T, id, operation string) Response {
	t.Helper()
	return exchange(t, m.Service, Request{Action: ActionPull, ID: id, OperationID: operation, Source: testRemote})
}

// holds reports whether the machine holds id as its own.
func (m *machine) holds(id string) bool {
	status, err := m.Status(id)
	return err == nil && status.Ownership == ownershipHome
}

// importing records id as the previous release does between its begin and
// its claim: a pull with the operation every machine shared.
func (m *machine) importing(t *testing.T, id string) {
	t.Helper()
	e, err := m.wire.BeginExport(t.Context(), id, previousOperation(id))
	if err != nil {
		t.Fatal(err)
	}
	if err = m.retainCatalogArtifact(e.Checkpoint, e.Stopped.CheckpointDigest); err != nil {
		t.Fatal(err)
	}
	if err = m.saveCatalog(localSession{Version: 1, ID: id, Source: testRemote, Operation: e.OperationID, Original: e,
		Committed: e.Stopped}); err != nil {
		t.Fatal(err)
	}
}

// refusedPull is the reply the reference promises a machine that began no
// pull and is refused the session; it has no copy, so it names none.
func refusedPull(t *testing.T, m *machine, reply Response, id string) {
	t.Helper()
	if !reply.Rejected || !strings.Contains(reply.Error, "the cluster did not hand session "+id+" over to this machine (") ||
		!strings.Contains(reply.Error, "as when another machine pulled it first") ||
		!strings.Contains(reply.Error, `"sproozi status `+id+` --cluster"`) || strings.Contains(reply.Error, "sproozi rm") {
		t.Errorf("the refused pull replied %+v", reply)
	}
	if _, err := m.readCatalog(id); !os.IsNotExist(err) {
		t.Errorf("the refused pull left an entry: %v", err)
	}
}

// Two machines with one cluster credential pull the same session with the
// same command. The first owns and resumes it; the second is refused, so one
// conversation never has two writers. It holds for the CLI of this release,
// which names no operation, and for the previous one, whose operation every
// machine shared.
func TestASecondMachineIsRefusedASessionAnotherClaimed(t *testing.T) {
	t.Parallel()
	for name, operation := range map[string]func(string) string{
		"this release's CLI":     func(string) string { return "" },
		"previous release's CLI": previousOperation,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			first, second := newMachine(t, c), newMachine(t, c)
			if reply := first.pull(t, c.id, operation(c.id)); reply.Error != "" {
				t.Fatalf("the first machine's pull replied %+v", reply)
			}
			if c.phase(t) != work.PhasePulled {
				t.Fatalf("the cluster reports %s", c.phase(t))
			}
			refusedPull(t, second, second.pull(t, c.id, operation(c.id)), c.id)
			owners := 0
			for _, m := range []*machine{first, second} {
				if _, err := m.Resume(t.Context(), c.id, uuid.NewString(), nil); err == nil {
					owners += m.local.activations
				}
			}
			if owners != 1 || !first.holds(c.id) || second.holds(c.id) {
				t.Fatalf("%d machines run a writer on session %s", owners, c.id)
			}
		})
	}
}

// Whatever reply a machine loses, and whether or not its service restarts,
// the same command finishes its own pull, and a later repeat changes nothing.
func TestAMachineRepeatsItsOwnPull(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]wire{
		"the begin's reply is lost": {loseBegins: 1},
		"the claim's reply is lost": {loseClaims: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			m, other := newMachine(t, c), newMachine(t, c)
			m.wire.loseBegins, m.wire.loseClaims = lose.loseBegins, lose.loseClaims
			if reply := m.pull(t, c.id, ""); reply.Error != errLostReply.Error() || reply.Rejected {
				t.Fatalf("a lost reply replied %+v", reply)
			}
			m.restart()
			if reply := m.pull(t, c.id, ""); reply.Error != "" || !m.holds(c.id) {
				t.Fatalf("the repeated pull replied %+v", reply)
			}
			if reply := m.pull(t, c.id, ""); reply.Error != "" {
				t.Fatalf("a repeat of the finished pull replied %+v", reply)
			}
			refusedPull(t, other, other.pull(t, c.id, ""), c.id)
		})
	}
}

// A machine that began a pull and was lost does not strand the session:
// another machine's pull replaces it. If the first returns, it is refused,
// keeps its copy, and the command its reply names removes that copy.
func TestAnotherMachineReplacesALostMachinesPull(t *testing.T) {
	t.Parallel()
	for name, begin := range map[string]func(*testing.T, *machine, string){
		"this release": func(t *testing.T, m *machine, id string) {
			m.refuseOneClaim(t, id)
		},
		"previous release": func(t *testing.T, m *machine, id string) { m.importing(t, id) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			lost, current := newMachine(t, c), newMachine(t, c)
			begin(t, lost, c.id)
			if c.phase(t) != work.PhaseExporting {
				t.Fatalf("the cluster reports %s", c.phase(t))
			}
			if reply := current.pull(t, c.id, ""); reply.Error != "" || !current.holds(c.id) {
				t.Fatalf("the replacing pull replied %+v", reply)
			}
			reply := lost.pull(t, c.id, "")
			if !reply.Rejected || !strings.Contains(reply.Error, `"sproozi rm `+c.id+`" removes it`) || lost.holds(c.id) {
				t.Fatalf("the replaced pull replied %+v", reply)
			}
			if reply = exchange(t, lost.Service, Request{Action: ActionRemove, ID: c.id}); reply.Error != "" {
				t.Fatalf("rm of the replaced pull replied %+v", reply)
			}
			if !current.holds(c.id) {
				t.Fatal("rm on the replaced machine took the session from its owner")
			}
		})
	}
}

// unreached never delivers a claim to the cluster.
type unreached struct{ WorkSource }

func (unreached) Claim(context.Context, string, string, string) (work.Export, error) {
	return work.Export{}, errLostReply
}

// refuseOneClaim begins a pull whose claim never reaches the cluster.
func (m *machine) refuseOneClaim(t *testing.T, id string) {
	t.Helper()
	m.SetWorkSources(map[string]WorkSource{testRemote: unreached{m.wire}})
	if reply := m.pull(t, id, ""); reply.Error == "" {
		t.Fatal("a claim that never arrived finished the pull")
	}
	m.SetWorkSources(map[string]WorkSource{testRemote: m.wire})
}

// A pull the previous release began and recorded keeps its own operation
// after the upgrade: pull finishes it, also when the cluster already
// recorded the claim, and rm asks with it.
func TestAPullThePreviousReleaseBeganFinishesAfterTheUpgrade(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		claimed bool
		finish  Request
		// refused is what rm replies when the cluster grants the claim.
		refused string
	}{
		"pull before the claim":             {finish: Request{Action: ActionPull, OperationID: ""}},
		"pull after the claim's lost reply": {claimed: true, finish: Request{Action: ActionPull}},
		"rm after the claim's lost reply":   {claimed: true, finish: Request{Action: ActionRemove}, refused: "again to remove it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			m, other := newMachine(t, c), newMachine(t, c)
			m.importing(t, c.id)
			if tc.claimed {
				r, err := m.readCatalog(c.id)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = m.wire.Claim(t.Context(), c.id, r.Operation, r.Original.Stopped.CheckpointDigest); err != nil {
					t.Fatal(err)
				}
			}
			tc.finish.ID = c.id
			reply := exchange(t, m.Service, tc.finish)
			if (reply.Error == "") != (tc.refused == "") || !strings.Contains(reply.Error, tc.refused) || !m.holds(c.id) {
				t.Fatalf("%s replied %+v", tc.finish.Action, reply)
			}
			refusedPull(t, other, other.pull(t, c.id, ""), c.id)
			refusedPull(t, other, other.pull(t, c.id, previousOperation(c.id)), c.id)
		})
	}
}

// --operation still names the pull's operation.
func TestAnExplicitPullOperationIsUsedAsGiven(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	m, operation := newMachine(t, c), uuid.NewString()
	if reply := m.pull(t, c.id, operation); reply.Error != "" {
		t.Fatalf("pull --operation replied %+v", reply)
	}
	if r, err := m.readCatalog(c.id); err != nil || r.Operation != operation {
		t.Fatalf("pull --operation %s recorded %s: %v", operation, r.Operation, err)
	}
}

// The installation keeps one ID: concurrent first uses agree on it, a
// restart reads it, and another installation has another. A damaged file is
// refused with its repair, never replaced on its own.
func TestPullOperationsBelongToTheInstallation(t *testing.T) {
	t.Parallel()
	a, _, _, _ := testService(t)
	b, _, _, _ := testService(t)
	id := uuid.NewString()
	operations := make([]string, 8)
	var wg sync.WaitGroup
	for i := range operations {
		wg.Go(func() { operations[i], _ = a.pullOperation(id) })
	}
	wg.Wait()
	restarted := &Service{config: a.config}
	again, err := restarted.pullOperation(id)
	if err != nil || !work.CanonicalID(again) {
		t.Fatalf("after a restart: %q %v", again, err)
	}
	for _, operation := range operations {
		if operation != again {
			t.Fatalf("one installation used %q and %q for one session", operation, again)
		}
	}
	if other, err := a.pullOperation(uuid.NewString()); err != nil || other == again {
		t.Fatalf("two sessions share operation %q: %v", other, err)
	}
	if other, err := b.pullOperation(id); err != nil || other == again {
		t.Fatalf("two installations share operation %q: %v", other, err)
	}
	path := filepath.Join(a.config.Directory, serviceIDFile)
	if err = testutil.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.pullOperation(id); err == nil || !strings.Contains(err.Error(), path) ||
		!strings.Contains(err.Error(), "move it aside") {
		t.Fatalf("a damaged file: %v", err)
	}
}
