package home

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"

	"github.com/andrewmccall/sproozi/internal/session"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

// sole returns the file of the machine's session id that keeps it from going on: its
// entry, the journal it runs by, or the only copy of its checkpoint.
func (m damagedMachine) sole(t *testing.T, kind string) string {
	t.Helper()
	switch kind {
	case "entry":
		return m.file("sessions", m.id+".json")
	case "journal":
		return m.file("journal", m.id+".json")
	}
	m.onlyCopy(t, m.id)
	return m.file("sessions", m.last(t, m.id)+".checkpoint")
}

// editSummary changes the first entry of a saved session, which describes it.
func editSummary(t *testing.T, data []byte, change func([]byte) []byte) []byte {
	t.Helper()
	z, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	from := tar.NewReader(z)
	header, err := from.Next()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := io.ReadAll(from)
	if err != nil {
		t.Fatal(err)
	}
	summary = change(summary)
	header.Size = int64(len(summary))
	var out bytes.Buffer
	w, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	to := tar.NewWriter(w)
	if err = to.WriteHeader(header); err == nil {
		_, err = to.Write(summary)
	}
	for err == nil {
		if header, err = from.Next(); err == nil {
			if err = to.WriteHeader(header); err == nil {
				_, err = io.Copy(to, from)
			}
		}
	}
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err = errors.Join(to.Close(), w.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// edit changes a field of the JSON in the session's file. A checkpoint that another
// release wrote is whole, so it has the name that its digest gives it.
func (m damagedMachine) edit(t *testing.T, path, field string, value any) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	change := func(data []byte) []byte {
		fields := map[string]json.RawMessage{}
		if err = json.Unmarshal(data, &fields); err == nil {
			fields[field], err = json.Marshal(value)
		}
		if err == nil {
			data, err = json.Marshal(fields)
		}
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if !strings.HasSuffix(path, ".checkpoint") {
		data = change(data)
	} else {
		data = editSummary(t, data, change)
		r, err := m.readCatalog(m.id)
		if err != nil {
			t.Fatal(err)
		}
		r.Committed.CheckpointDigest = fmt.Sprintf("%x", sha256.Sum256(data))
		if err = m.saveCatalog(r); err != nil {
			t.Fatal(err)
		}
		remove(t, path)
		path = filepath.Join(filepath.Dir(path), r.Committed.CheckpointDigest+".checkpoint")
	}
	if err = testutil.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// rm is advised only for a session whose content is proven lost, and then works. For
// any other trouble with its file rm refuses and deletes nothing, and once the advice is
// followed the session goes on.
func TestOnlyProvenLossAdvisesRemoval(t *testing.T) {
	t.Parallel()
	change := func(f func(t *testing.T, path string)) func(*testing.T, damagedMachine, string) string {
		return func(t *testing.T, _ damagedMachine, path string) string { t.Helper(); f(t, path); return path }
	}
	write := func(data string) func(*testing.T, damagedMachine, string) string {
		return change(func(t *testing.T, path string) {
			if err := testutil.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
	set := func(field string, value any) func(*testing.T, damagedMachine, string) string {
		return func(t *testing.T, m damagedMachine, path string) string { return m.edit(t, path, field, value) }
	}
	mode := func(bits os.FileMode) func(*testing.T, damagedMachine, string) string {
		return change(func(t *testing.T, path string) {
			if err := os.Chmod(path, bits); err != nil {
				t.Fatal(err)
			}
		})
	}
	every := []string{"entry", "journal", "checkpoint"}
	records := every[:2]
	for name, test := range map[string]struct {
		kinds []string
		spoil func(t *testing.T, m damagedMachine, path string) string
		phase Phase
		next  string
		unix  bool
	}{
		"missing":         {every[1:], change(remove), PhaseDamaged, "sproozi rm ", false},
		"empty":           {every, change(empty), PhaseDamaged, "sproozi rm ", false},
		"cut short":       {every, change(halve), PhaseDamaged, "sproozi rm ", false},
		"zeros":           {every, write("\x00\x00\x00\x00"), PhaseDamaged, "sproozi rm ", false},
		"trailing data":   {every, change(appendJunk), PhaseDamaged, "sproozi rm ", false},
		"earlier version": {[]string{"journal"}, set("version", session.JournalVersion-1), PhaseDamaged, "sproozi rm ", false},

		"new field":       {every, set("future", true), PhaseNeedsUpdate, updateFirst, false},
		"later version":   {every, set("version", 99), PhaseNeedsUpdate, updateFirst, false},
		"another form":    {records, set("version", "three"), PhaseNeedsUpdate, updateFirst, false},
		"new agent":       {[]string{"journal"}, set("harness", "future-agent"), PhaseNeedsUpdate, updateFirst, false},
		"new value":       {[]string{"entry"}, set("source", ""), PhaseNeedsUpdate, updateFirst, false},
		"another session": {records, set("id", uuid.NewString()), PhaseUnusable, "restore the file", false},

		"readable by all": {every, mode(0o644), PhaseUnusable, "chmod 600 ", true},
		"unreadable":      {every, mode(0), PhaseUnusable, "chmod 600 ", true},
		"a link":          {every, change(link), PhaseUnusable, "replace the link ", true},
		"a directory":     {every, change(folder), PhaseUnusable, "move ", true},
	} {
		for _, kind := range test.kinds {
			t.Run(kind+" "+name, func(t *testing.T) {
				t.Parallel()
				if test.unix && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
					t.Skip("needs the permissions and links of an ordinary Unix user")
				}
				state := "stopped"
				if kind == "journal" {
					state = "running"
				}
				m := newDamagedMachine(t, state)
				m.local.running = []string{m.id}
				path := m.sole(t, kind)
				entry := m.file("sessions", m.id+".json")
				ours, whole := readAll(t, path), readAll(t, entry)
				spoiled := test.spoil(t, m, path)
				file := filepath.Base(spoiled)
				kept := keptContent(t, m.Service)
				m.reclaim()
				next := m.listed(t, m.id, file)
				r := exchange(t, m.Service, Request{Action: ActionStatus, ID: m.id})
				if r.Status.Phase != string(test.phase) || !strings.HasPrefix(next, test.next) || !r.Status.StillRunning {
					t.Fatalf("%s with %q, want %s with %q: %+v", r.Status.Phase, next, test.phase, test.next, r.Status)
				}
				resume := exchange(t, m.Service, Request{Action: ActionResume, ID: m.id, OperationID: uuid.NewString()})
				removed := exchange(t, m.Service, Request{Action: ActionRemove, ID: m.id})
				if !resume.Rejected || !strings.Contains(resume.Error, next) {
					t.Fatalf("resume replied %+v", resume)
				}
				if test.phase == PhaseDamaged {
					if removed.Error != "" || m.held() != "" {
						t.Fatalf("rm replied %+v; held by %q", removed, m.held())
					}
					return
				}
				for _, text := range []string{m.held(), resume.Error, removed.Error} {
					if !strings.Contains(text, next) || strings.Contains(text, "sproozi rm") || strings.Contains(text, "damaged") {
						t.Fatalf("the advice is %q", text)
					}
				}
				if !removed.Rejected || len(m.local.ended) != 0 || !slices.Equal(keptContent(t, m.Service), kept) {
					t.Fatalf("rm touched the session: %+v", removed)
				}

				if command, ok := strings.CutPrefix(next, "chmod "); ok {
					// The command itself, as a person runs it.
					if out, err := exec.CommandContext(t.Context(), "sh", "-c", "chmod "+command).CombinedOutput(); err != nil {
						t.Fatalf("%s: %v: %s", next, err, out)
					}
				} else {
					// The file as it was: what a newer release reads in it, what the link
					// points to, or a backup.
					if spoiled != path {
						remove(t, spoiled)
					}
					if err := os.RemoveAll(path); err != nil {
						t.Fatal(err)
					}
					for name, data := range map[string][]byte{path: ours, entry: whole} {
						if err := testutil.WriteFile(name, data, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				m.goesOn(t, state)
			})
		}
	}
}

// An error that nobody thought of says nothing about the content of a whole file.
func TestAnUnknownErrorIsNoProofOfLoss(t *testing.T) {
	t.Parallel()
	odd := errors.New("odd")
	for _, kind := range []string{"entry", "journal", "checkpoint"} {
		m := newDamagedMachine(t, "stopped")
		path := m.sole(t, kind)
		d := m.newDamage(m.id, path, odd, nil, "")
		if d.phase != PhaseUnusable || d.next() != "" || strings.Contains(d.text(), "sproozi rm") ||
			!strings.Contains(d.text(), "odd; correct that, then try again") {
			t.Fatalf("%s: %+v: %s", kind, d, d.text())
		}
		// Nor does a folder that isn't there say that the file is lost.
		if v := judge(filepath.Join(m.file("gone"), filepath.Base(path)), odd); v.phase != PhaseUnusable {
			t.Fatalf("%s in a missing folder: %+v", kind, v)
		}
	}
	if d := (&damage{id: "x"}); strings.Contains(d.text(), "rm") || d.next() != "" {
		t.Fatalf("no verdict advises %q", d.text())
	}
}

// With the entry lost, a journal that may be whole is named first: rm would delete it.
func TestALostEntryDoesNotCostAWholeJournal(t *testing.T) {
	t.Parallel()
	m := newDamagedMachine(t, "running")
	journal := m.file("journal", m.id+".json")
	empty(t, m.file("sessions", m.id+".json"))
	m.edit(t, journal, "future", true)
	m.reclaim()
	if next := m.listed(t, m.id, m.id+".json"); next != updateFirst {
		t.Fatalf("the way out is %q", next)
	}
	if r := exchange(t, m.Service, Request{Action: ActionRemove, ID: m.id}); !r.Rejected {
		t.Fatalf("rm replied %+v", r)
	}
	if _, err := os.Stat(journal); err != nil {
		t.Fatal(err)
	}
}

// A lost checkpoint whose copy only can't be read now isn't lost.
func TestACopyThatCanBeReadAgainIsNotLost(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix permissions")
	}
	m := newDamagedMachine(t, "stopped")
	saved := m.file("journal", "checkpoints", m.last(t, m.id)+".json")
	empty(t, m.file("sessions", m.last(t, m.id)+".checkpoint"))
	if err := os.Chmod(saved, 0o644); err != nil {
		t.Fatal(err)
	}
	m.reclaim()
	if next := m.listed(t, m.id, filepath.Base(saved)); !strings.HasPrefix(next, "chmod 600 ") {
		t.Fatalf("the way out is %q", next)
	}
	if err := os.Chmod(saved, 0o600); err != nil {
		t.Fatal(err)
	}
	m.goesOn(t, "stopped")
}

// Only a file that is still lost when rm comes to delete the entry costs the session:
// not one put right while the person was asked, nor while rm stopped what ran.
func TestAFilePutRightDuringRemovalIsKept(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"asked", "stopping"} {
		for _, kind := range []string{"entry", "journal", "checkpoint", "entry of a running session"} {
			t.Run(when+" "+kind, func(t *testing.T) {
				t.Parallel()
				state, cancels := "stopped", kind == "entry of a running session"
				if kind == "journal" || cancels {
					state = "running"
				}
				m := newDamagedMachine(t, state)
				file, _, _ := strings.Cut(kind, " ")
				path, journal := m.sole(t, file), m.file("journal", m.id+".json")
				whole := map[string][]byte{path: readAll(t, path)}
				if !cancels {
					// Without its journal, what the execution runs is ended by EndVisits.
					whole[journal] = readAll(t, journal)
				}
				for name := range whole {
					empty(t, name)
				}
				putRight := func() {
					for name, data := range whole {
						if err := testutil.WriteFile(name, data, 0o600); err != nil {
							t.Error(err)
						}
					}
				}
				asked := exchange(t, m.Service, Request{Action: ActionStatus, ID: m.id})
				if asked.Status.Phase != string(PhaseDamaged) {
					t.Fatalf("status: %+v", asked.Status)
				}
				if when == "asked" {
					putRight()
				} else {
					m.local.ending, m.local.aborting = putRight, putRight
				}
				r := exchange(t, m.Service, Request{Action: ActionRemove, ID: m.id, Confirmed: asked.Status.Verdict()})
				if !r.Rejected || strings.Contains(r.Error, "sproozi rm") || len(m.local.ended) != 0 != (when == "stopping" && !cancels) {
					t.Fatalf("rm replied %+v after ending %v", r, m.local.ended)
				}
				for name, data := range whole {
					if !slices.Equal(readAll(t, name), data) {
						t.Fatalf("%s changed", name)
					}
				}
				m.local.ending, m.local.aborting = nil, nil
				if after := exchange(t, m.Service, Request{Action: ActionStatus, ID: m.id}); after.Status.Problem != "" {
					t.Fatalf("status afterwards: %+v", after.Status)
				}
				// The reply says whether the session can be continued, and that is so.
				if lost := when == "stopping" && state == "running"; lost != strings.Contains(r.Error, "can't be continued") {
					t.Fatalf("rm replied %q", r.Error)
				} else if lost {
					resume := exchange(t, m.Service, Request{Action: ActionResume, ID: m.id, OperationID: uuid.NewString()})
					if resume.Error == "" {
						t.Fatal("the session was continued")
					}
					return
				}
				m.goesOn(t, state)
			})
		}
	}
}

// A confirmation holds for what the person was told, and a script that was told nothing
// removes what is damaged when it asks.
func TestAConfirmedRemovalOfTheSameDamageGoesAhead(t *testing.T) {
	t.Parallel()
	for _, confirmed := range []bool{true, false} {
		m := newDamagedMachine(t, "stopped")
		empty(t, m.file("sessions", m.id+".json"))
		q := Request{Action: ActionRemove, ID: m.id}
		if confirmed {
			q.Confirmed = exchange(t, m.Service, Request{Action: ActionStatus, ID: m.id}).Status.Verdict()
		}
		if r := exchange(t, m.Service, q); r.Error != "" {
			t.Fatalf("rm replied %+v", r)
		}
	}
}

// While a session's entry can't be read but may be whole, nothing says which of its
// executions it went on without, so none of them is called damaged.
func TestAnUnreadEntryBlamesNoneOfItsExecutions(t *testing.T) {
	t.Parallel()
	for _, emptied := range []bool{false, true} {
		m := newDamagedMachine(t, "stopped")
		for range 2 {
			digest := m.last(t, m.id)
			m.local.artifact, m.local.digest = readAll(t, m.file("sessions", digest+".checkpoint")), digest
			if _, err := m.Resume(t.Context(), m.id, uuid.NewString(), nil); err != nil {
				t.Fatal(err)
			}
			m.local.artifact, m.local.digest = largeArtifact(t, 1)
			if _, err := m.Stop(t.Context(), m.id, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
		}
		m.reclaim()
		r, err := m.readCatalog(m.id)
		if err != nil || len(r.Executions) != 3 || m.held() != "" {
			t.Fatalf("%+v, held by %q: %v", r.Executions, m.held(), err)
		}
		if emptied {
			// Its journal can't say whose it is either.
			empty(t, m.file("journal", r.Executions[1]+".json"))
		}
		entry := m.file("sessions", m.id+".json")
		whole := readAll(t, entry)
		m.edit(t, entry, "future", true)
		m.reclaim()
		if next := m.listed(t, m.id, m.id+".json"); next != updateFirst || strings.Contains(m.held(), "sproozi rm") {
			t.Fatalf("the way out is %q; held by %q", next, m.held())
		}
		for _, execution := range r.Executions {
			status := exchange(t, m.Service, Request{Action: ActionStatus, ID: execution})
			removed := exchange(t, m.Service, Request{Action: ActionRemove, ID: execution})
			if status.Status != nil && strings.Contains(status.Status.Next, "sproozi rm") || removed.Error == "" ||
				strings.Contains(removed.Error, "sproozi rm") {
				t.Fatalf("execution %s: status %+v; rm %+v", execution, status.Status, removed)
			}
			readAll(t, m.file("journal", execution+".json"))
		}
		if err = testutil.WriteFile(entry, whole, 0o600); err != nil {
			t.Fatal(err)
		}
		m.goesOn(t, "stopped")
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func appendJunk(t *testing.T, path string) {
	t.Helper()
	if err := testutil.WriteFile(path, append(readAll(t, path), "{"...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, path string) {
	t.Helper()
	elsewhere := filepath.Join(testutil.PrivateDir(t), "whole")
	err := os.Rename(path, elsewhere)
	if err == nil {
		err = os.Symlink(elsewhere, path)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func folder(t *testing.T, path string) {
	t.Helper()
	remove(t, path)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}
