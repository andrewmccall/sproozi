//go:build linux || darwin

package localsetup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andrewmccall/sproozi/internal/harness"
	"github.com/andrewmccall/sproozi/internal/privatefs"
	"github.com/andrewmccall/sproozi/internal/session/home"
	"github.com/andrewmccall/sproozi/internal/testutil"
)

const (
	otherImage = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// savedID is the session that retain and damage leave in an installation.
	savedID = "5f0f3c52-0c0e-4b6e-9a53-0f2b6f1f7a10"
)

func override(id string) Image {
	return Image{Reference: id, ID: id, Source: SourceOverride, Contract: helperContract}
}

// usedInstallation is a set-up installation whose service has started before,
// under a root short enough for the control socket.
func usedInstallation(t *testing.T) (Layout, Installation) {
	t.Helper()
	root, err := privatefs.TempDir("/tmp", "sz")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	_, inst := testInstallation(t)
	l := Layout{Root: root}
	if err = l.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	if err = writeConfig(l, renderConfig(l, inst, DefaultInstructions), false); err != nil {
		t.Fatal(err)
	}
	if err = l.save(inst); err != nil {
		t.Fatal(err)
	}
	docker := filepath.Join(l.State(), "docker")
	if err = privatefs.EnsureDir(docker); err != nil {
		t.Fatal(err)
	}
	if err = privatefs.Replace(docker, "config.json", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	return l, inst
}

// retain adds a session that stopped on this machine.
func retain(t *testing.T, l Layout) {
	t.Helper()
	entry := strings.ReplaceAll(`{"version":1,"id":"ID","source":"home","operation":"a3c1c0de-5b7e-4d0c-8a51-6d2f5f7f0c11","claimed":true,
 "original":{"id":"ID","operationId":"a3c1c0de-5b7e-4d0c-8a51-6d2f5f7f0c11","harness":"codex","claimed":true},
 "committed":{"launch":{"placement":"local","harness":"codex"}}}`, "ID", savedID)
	dir := filepath.Join(l.State(), "sessions")
	if err := privatefs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := privatefs.Replace(dir, savedID+".json", []byte(entry)); err != nil {
		t.Fatal(err)
	}
}

// damage adds a session whose record can't be read.
func damage(t *testing.T, l Layout) {
	t.Helper()
	dir := filepath.Join(l.State(), "sessions")
	if err := privatefs.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := privatefs.Replace(dir, savedID+".json", []byte("{")); err != nil {
		t.Fatal(err)
	}
}

// wantImages checks the recorded image and the configured one.
func wantImages(t *testing.T, l Layout, recorded, configured string) {
	t.Helper()
	inst, err := LoadInstallation(l)
	if err != nil {
		t.Fatal(err)
	}
	c, err := home.ReadConfig(l.Config())
	if err != nil {
		t.Fatal(err)
	}
	if inst.Image.ID != recorded || !names(c, configured) {
		t.Fatalf("recorded %s, configured %s; want %s and %s", inst.Image.ID, c.Local.NativeImageID, recorded, configured)
	}
}

// An installation that has run sessions, and has none left, changes its image
// in both places that name it.
func TestImageChangesOnceNoSessionIsLeft(t *testing.T) {
	l, inst := usedInstallation(t)
	if err := adoptImage(t.Context(), l, inst.ID, override(otherImage), ""); err != nil {
		t.Fatal(err)
	}
	wantImages(t, l, otherImage, otherImage)
}

// A session that stopped here resumes in the new image, so it doesn't hold the
// earlier one, which may be unable to open what this release saved.
func TestStoppedSessionLeavesTheImageFree(t *testing.T) {
	l, inst := usedInstallation(t)
	retain(t, l)
	if err := adoptImage(t.Context(), l, inst.ID, override(otherImage), ""); err != nil {
		t.Fatal(err)
	}
	wantImages(t, l, otherImage, otherImage)
}

// A session that needs the image is named with the command that ends that.
func TestDamagedSessionKeepsTheImage(t *testing.T) {
	l, inst := usedInstallation(t)
	damage(t, l)
	err := adoptImage(t.Context(), l, inst.ID, override(otherImage), "")
	used, ok := errors.AsType[*ImageInUseError](err)
	if !ok || len(used.Uses) != 1 || !strings.Contains(err.Error(), savedID+" (") ||
		!strings.Contains(err.Error(), `"sproozi rm `+savedID+`"`) {
		t.Fatalf("refusal: %v", err)
	}
	wantImages(t, l, testImage, testImage)
}

// The journal names an image the configuration does not, as after an
// interrupted change or an earlier release's refused one. Repeating the
// change finishes it; while a session still needs the configured image, the
// journal goes back to naming that one.
func TestHalfSavedImageChangeIsRepaired(t *testing.T) {
	for _, needed := range []bool{false, true} {
		l, inst := usedInstallation(t)
		image := override(otherImage)
		inst.Image = &image
		if err := l.save(inst); err != nil {
			t.Fatal(err)
		}
		if !needed {
			if err := adoptImage(t.Context(), l, inst.ID, image, ""); err != nil {
				t.Fatal(err)
			}
			wantImages(t, l, otherImage, otherImage)
			continue
		}
		damage(t, l)
		if _, ok := errors.AsType[*ImageInUseError](adoptImage(t.Context(), l, inst.ID, image, "")); !ok {
			t.Fatal("the image changed under a session that needs it")
		}
		wantImages(t, l, testImage, testImage)
	}
}

// savedFiles is what the installation's journal and configuration hold.
func savedFiles(t *testing.T, l Layout) string {
	t.Helper()
	var all []byte
	for _, path := range []string{l.Installation(), l.Config()} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, data...)
	}
	return string(all)
}

// The service would refuse to start with another image while a visit that
// ended still has containers or a workspace, so the change waits for their
// removal and writes nothing before it.
func TestImageChangeWaitsForEndedVisitsToBeRemoved(t *testing.T) {
	l, inst := usedInstallation(t)
	record := func(data string) {
		if err := privatefs.Replace(filepath.Join(l.State(), "docker"), "spz-ended.json", []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	record(`{"removed":false}`)
	before := savedFiles(t, l)
	err := adoptImage(t.Context(), l, inst.ID, override(otherImage), "")
	if err == nil || !strings.Contains(err.Error(), "1 ended execution(s) are not removed yet") {
		t.Fatalf("change over an ended visit's containers: %v", err)
	}
	if savedFiles(t, l) != before {
		t.Fatal("the refused change wrote a file")
	}
	wantImages(t, l, testImage, testImage)
	record(`{"removed":true}`)
	if err = adoptImage(t.Context(), l, inst.ID, override(otherImage), ""); err != nil {
		t.Fatal(err)
	}
	wantImages(t, l, otherImage, otherImage)
}

// A setup that started over and stopped before its image step leaves a
// journal without an image beside the earlier configuration. A session still
// keeps that configuration's image, and the refusal writes nothing.
func TestSessionKeepsTheImageOfAJournalWithoutOne(t *testing.T) {
	l, inst := usedInstallation(t)
	damage(t, l)
	inst.Image = nil
	if err := l.save(inst); err != nil {
		t.Fatal(err)
	}
	before := savedFiles(t, l)
	if _, ok := errors.AsType[*ImageInUseError](adoptImage(t.Context(), l, inst.ID, override(otherImage), "")); !ok {
		t.Fatal("the image changed under a session that needs it")
	}
	if savedFiles(t, l) != before {
		t.Fatal("the refused change wrote a file")
	}
}

// No service can start between the check for sessions and the change, and a
// service that holds the state directory refuses the change.
func TestImageChangeHoldsTheStateDirectory(t *testing.T) {
	l, inst := usedInstallation(t)
	c := renderConfig(l, inst, DefaultInstructions)
	brief, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	ran := false
	if err := whileFree(t.Context(), l, c, func() error {
		ran = true
		if idle, err := home.HoldIdle(brief, c); err == nil {
			return errors.Join(errors.New("the state directory was free during the change"), idle.Close())
		}
		return nil
	}); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	idle, err := home.HoldIdle(t.Context(), c)
	if err != nil {
		t.Fatalf("the state directory stayed held: %v", err)
	}
	err = adoptImage(brief, l, inst.ID, override(otherImage), "")
	if err == nil || !strings.Contains(err.Error(), "another Sproozi service is using directory") {
		t.Fatalf("change under a held directory: %v", err)
	}
	if err = idle.Close(); err != nil {
		t.Fatal(err)
	}
	wantImages(t, l, testImage, testImage)
}

// An idle running service is replaced by one that reads the new image.
func TestImageChangeRestartsARunningService(t *testing.T) {
	l, inst := usedInstallation(t)
	c := renderConfig(l, inst, DefaultInstructions)
	t.Setenv(fakeServiceSocket, home.SocketPath(c.Directory))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	before, err := StartService(t.Context(), l, c, executable, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = StopService(context.Background(), l, c, false, 5*time.Second) })
	if err = adoptImage(t.Context(), l, inst.ID, override(otherImage), executable); err != nil {
		t.Fatal(err)
	}
	after := ServiceState(t.Context(), l, c)
	if !after.Running || after.PID == before.PID {
		t.Fatalf("service before %+v, after %+v", before, after)
	}
	wantImages(t, l, otherImage, otherImage)
}

// A sproozi init that writes the journal while an image is resolved keeps its
// changes, and an image resolved for one installation is never recorded in
// another that replaced it meanwhile.
func TestAdoptedImageReadsTheJournalUnderTheLock(t *testing.T) {
	l, inst := usedInstallation(t)
	concurrent := inst
	concurrent.Harnesses = append(slices.Clone(inst.Harnesses), Harness{Harness: harness.NativeClaude,
		Name: claudePlacement, Port: 18444, ProviderURL: anthropicURL})
	concurrent.done("pki")
	if err := l.save(concurrent); err != nil {
		t.Fatal(err)
	}
	if err := adoptImage(t.Context(), l, "ffffffff", override(otherImage), ""); err == nil {
		t.Fatal("image resolved for another installation was adopted")
	}
	if err := adoptImage(t.Context(), l, inst.ID, override(otherImage), ""); err != nil {
		t.Fatal(err)
	}
	got, err := LoadInstallation(l)
	if err != nil || len(got.Harnesses) != 2 || got.Stages["pki"].Completed.IsZero() {
		t.Fatalf("concurrent journal changes lost: %+v %v", got, err)
	}
	wantImages(t, l, otherImage, otherImage)
}

// fakeDocker is a docker command that holds every image except those whose
// digest a file in the returned directory names.
func fakeDocker(t *testing.T) (Docker, string) {
	t.Helper()
	dir := testutil.PrivateDir(t)
	script := `#!/bin/sh
for last; do :; done
case " $* " in
*" image inspect "*) id="sha256:${last##*sha256:}"; [ -e "` + dir + `/$id" ] && exit 1; echo "$id" ;;
*" probe contract "*) echo 1 ;;
*" pull "*) rm -f "` + dir + `/sha256:${last##*sha256:}" ;;
*) exit 1 ;;
esac
`
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return Docker{Binary: path, Socket: "/nonexistent", Config: dir}, dir
}

// What sproozi init does with the image, by what it was asked for, where the
// recorded image came from and whether a session needs it.
func TestInitSettlesTheImage(t *testing.T) {
	earlier, release := "example.com/native@"+testImage, "example.com/native@"+otherImage
	previous := releaseNative
	releaseNative = release
	t.Cleanup(func() { releaseNative = previous })
	for name, tc := range map[string]struct {
		recorded  Image
		request   ImageRequest
		needed    bool
		missing   bool
		recordAs  string // when set, the journal alone names this image
		want      string
		refused   bool
		wantFinal string // the source afterwards
	}{
		"plain, upgraded release":            {recorded: Image{Reference: earlier, ID: testImage, Source: SourceRelease}, want: otherImage, wantFinal: SourceRelease},
		"plain, upgraded release, session":   {recorded: Image{Reference: earlier, ID: testImage, Source: SourceRelease}, needed: true, want: testImage, wantFinal: SourceRelease},
		"plain, upgraded, session, pruned":   {recorded: Image{Reference: earlier, ID: testImage, Source: SourceRelease}, needed: true, missing: true, want: testImage, wantFinal: SourceRelease},
		"plain, chosen image":                {recorded: override(testImage), want: testImage, wantFinal: SourceOverride},
		"plain, half-saved":                  {recorded: override(testImage), recordAs: otherImage, want: otherImage, wantFinal: SourceOverride},
		"plain, half-saved, session":         {recorded: override(testImage), recordAs: otherImage, needed: true, want: testImage, wantFinal: SourceOverride},
		"asked":                              {recorded: override(testImage), request: ImageRequest{Reference: otherImage}, want: otherImage, wantFinal: SourceOverride},
		"asked, session":                     {recorded: override(testImage), request: ImageRequest{Reference: otherImage}, needed: true, refused: true, want: testImage, wantFinal: SourceOverride},
		"asked again, half-saved":            {recorded: override(testImage), request: ImageRequest{Reference: otherImage}, recordAs: otherImage, want: otherImage, wantFinal: SourceOverride},
		"asked for the same release's image": {recorded: Image{Reference: release, ID: otherImage, Source: SourceRelease}, request: ImageRequest{Reference: release}, want: otherImage, wantFinal: SourceRelease},
	} {
		t.Run(name, func(t *testing.T) {
			l, inst := usedInstallation(t)
			docker, gone := fakeDocker(t)
			inst.Image = &tc.recorded
			if err := writeConfig(l, renderConfig(l, inst, DefaultInstructions), false); err != nil {
				t.Fatal(err)
			}
			if tc.recordAs != "" {
				image := override(tc.recordAs)
				inst.Image = &image
			}
			if err := l.save(inst); err != nil {
				t.Fatal(err)
			}
			if tc.needed {
				damage(t, l)
			}
			if tc.missing {
				if err := os.WriteFile(filepath.Join(gone, tc.recorded.ID), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			i := &installer{l: l, inst: inst, docker: docker, o: Options{Image: tc.request, Progress: io.Discard}}
			if err := i.prepareImage(t.Context()); (err != nil) != tc.refused {
				t.Fatalf("refused=%v, want %v: %v", err != nil, tc.refused, err)
			}
			wantImages(t, l, tc.want, tc.want)
			if got, _ := LoadInstallation(l); got.Image.Source != tc.wantFinal {
				t.Fatalf("source %s, want %s", got.Image.Source, tc.wantFinal)
			}
		})
	}
}
