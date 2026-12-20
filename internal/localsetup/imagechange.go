package localsetup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/andrewmccall/sproozi/internal/session/home"
)

// The agent image is named in two files: installation.json records what setup
// chose, and config.json is what the service runs sessions with. changeImage
// is the only code that changes either. It writes installation.json first, so
// after an interruption, or the half-saved change an earlier release could
// leave, config.json is brought to the recorded image by the next run.

// ImageInUseError refuses to change the image sessions still need (ADR 0029).
type ImageInUseError struct {
	// Image is the one they need, which stays the installation's.
	Image string
	Uses  []home.ImageUse
}

// shownUses bounds how many sessions a refusal lists.
const shownUses = 8

func (e *ImageInUseError) Error() string {
	shown := make([]string, 0, shownUses)
	for _, use := range e.Uses[:min(len(e.Uses), shownUses)] {
		shown = append(shown, fmt.Sprintf("%s (%s)", use.ID, use.Phase))
	}
	if more := len(e.Uses) - shownUses; more > 0 {
		shown = append(shown, fmt.Sprintf("and %d more in \"sproozi ls\"", more))
	}
	return fmt.Sprintf("%d session(s) still need the current agent image: %s", len(e.Uses), strings.Join(shown, ", "))
}

// Next names the command that frees the image from each session, and what it
// costs.
func (e *ImageInUseError) Next() string {
	commands := make([]string, 0, shownUses)
	costs := map[string]string{"rm": "rm deletes a stopped session and its saved work",
		"cancel": "cancel ends an unfinished session and discards its work since its last stop",
		"stop":   "stop ends a session in a cluster and keeps its work"}
	var explained []string
	unusable := 0
	for index, use := range e.Uses {
		if use.Command == "" {
			unusable++
			continue
		}
		if index < shownUses {
			commands = append(commands, fmt.Sprintf("\"sproozi %s %s\"", use.Command, use.ID))
		}
		if cost := costs[use.Command]; !slices.Contains(explained, cost) {
			explained = append(explained, cost)
		}
	}
	first := "they can't be used now: do what \"sproozi ls\" says of each"
	if unusable == len(e.Uses) {
		return first + ", then run this command again"
	}
	if unusable == 0 {
		first = ""
	} else {
		first = fmt.Sprintf("%d can't be used now: do what \"sproozi ls\" says of each; for the others, ", unusable)
	}
	return first + fmt.Sprintf("finish with them, run %s, then run this command again (%s)", strings.Join(commands, " and "),
		strings.Join(explained, "; "))
}

// inUse is the refusal for uses, or nil when there are none.
func inUse(c home.Config, uses []home.ImageUse) error {
	if len(uses) == 0 {
		return nil
	}
	e := &ImageInUseError{Image: c.Local.NativeImageID, Uses: uses}
	return fail("image", e, e.Next())
}

// names reports a configuration that runs every sandbox role from image id.
func names(c home.Config, id string) bool {
	return c.Local.NativeImageID == id && c.Local.HelperImageID == id && c.Local.AnchorImageID == id
}

// matches reports a request that names the image i again.
func (i *Image) matches(r ImageRequest) bool {
	return i != nil && r.BuildSource == "" && r.Reference != "" && (r.Reference == i.Reference || r.Reference == i.ID)
}

// ReleaseImageChange is this CLI release's image when the installation still
// has the one an earlier release gave it, or "". An image chosen with --image
// or --build stays until another is chosen.
func ReleaseImageChange(inst Installation) string {
	release := ReleaseImage()
	if inst.Image == nil || inst.Image.Source != SourceRelease || inst.Image.Reference == release {
		return ""
	}
	return release
}

// EarlierImageLoses is what an installation risks while it keeps the agent image
// of an earlier release, and how to change it.
const EarlierImageLoses = "in the earlier one, a session can lose its work since the last save when you quit the agent or " +
	"it crashes, at its deadline, or when it is too large to save. To change it: sproozi images prepare"

// placedConfig is the configuration sessions in the state directory run
// under: the saved one, or, when its file is missing, what setup would write.
// ok is false while setup has never got that far, so no session can exist.
func placedConfig(l Layout, inst Installation) (c home.Config, saved, ok bool, err error) {
	if c, saved, err = readExistingConfig(l); err != nil || saved {
		return c, saved, err == nil, err
	}
	if inst.Docker == nil || inst.Image == nil || inst.Network == nil || inst.Endpoint == nil || len(inst.Harnesses) == 0 {
		return c, false, false, nil
	}
	return renderConfig(l, inst, DefaultInstructions), false, true, nil
}

// checkImageFree refuses, as changeImage would, while a session needs the
// current image, so a caller can ask before it pulls another. It changes
// nothing.
func checkImageFree(ctx context.Context, l Layout, inst Installation) error {
	c, _, ok, err := placedConfig(l, inst)
	if err != nil || !ok {
		return err
	}
	status := ServiceState(ctx, l, c)
	if err = status.notReady(); err != nil {
		return err
	}
	if status.Running {
		return inUse(c, home.ImageUses(c, status.sessions))
	}
	return whileFree(ctx, l, c, func() error { return nil })
}

// whileFree runs change while no service can start on the state directory,
// and only if no session there needs the configured image.
func whileFree(ctx context.Context, l Layout, c home.Config, change func() error) (err error) {
	hold, cancel := context.WithTimeout(ctx, exitTimeout)
	defer cancel()
	idle, err := home.HoldIdle(hold, c)
	if err != nil {
		return fail("image", err, "run \"sproozi service stop\", then run this command again")
	}
	defer func() { err = errors.Join(err, idle.Close()) }()
	uses, unremoved, err := idle.ImageUses()
	if err != nil {
		return fail("image", err, "")
	}
	if err = inUse(c, uses); err != nil {
		return err
	}
	if unremoved != 0 {
		return fail("image", fmt.Errorf("the containers or workspaces of %d ended execution(s) are not removed yet", unremoved),
			"run \"sproozi service start\", which removes them, and this command again a minute later; if it still "+
				"refuses, read "+l.ServiceLog()+" for the reason")
	}
	return change()
}

// changeImage makes image the installation's: in inst and its file, and in
// the configuration. The caller holds the setup lock. It refuses with
// ImageInUseError while a session needs the current image. It stops an idle
// running service first, because a service reads the image only when it
// starts; restart then tells the caller to start it again. When it fails it
// starts that service again itself.
func changeImage(ctx context.Context, l Layout, inst *Installation, image Image, executable string) (restart bool, err error) {
	record := func(i Image) error {
		inst.Image = &i
		return l.save(*inst)
	}
	c, saved, ok, err := placedConfig(l, *inst)
	if err != nil {
		return false, err
	}
	if !ok || names(c, image.ID) {
		// Only the record changes. A service that runs may have started with
		// the image the record named.
		restart = ok && inst.Image != nil && inst.Image.ID != image.ID
		if inst.Image != nil && *inst.Image == image {
			return false, nil
		}
		return restart, record(image)
	}
	defer func() {
		if _, used := errors.AsType[*ImageInUseError](err); used && inst.Image != nil && c.Local.NativeImageID != inst.Image.ID {
			// The sessions hold the configured image, so that one stays the
			// installation's. It keeps its source, so a later release still
			// replaces it.
			kept := Image{Reference: c.Local.NativeImageID, ID: c.Local.NativeImageID,
				Source: inst.Image.Source, Contract: inst.Image.Contract}
			err = errors.Join(err, record(kept))
		}
	}()
	status := ServiceState(ctx, l, c)
	if err = status.notReady(); err != nil {
		return false, err
	}
	if status.Running {
		if err = inUse(c, home.ImageUses(c, status.sessions)); err != nil {
			return false, err
		}
		if _, err = StopService(ctx, l, c, false, stopTimeout); err != nil {
			return false, err
		}
	}
	err = whileFree(ctx, l, c, func() error {
		if err := record(image); err != nil || !saved {
			return err
		}
		next := c
		next.Local.NativeImageID, next.Local.HelperImageID, next.Local.AnchorImageID = image.ID, image.ID, image.ID
		return writeConfig(l, next, true)
	})
	if err != nil && status.Running {
		// A session that began just before the stop needs its gateway back.
		_, startErr := StartService(ctx, l, c, executable, startTimeout)
		return false, errors.Join(err, startErr)
	}
	return status.Running, err
}

// PrepareImage resolves an image and makes it the installation's, restarting
// a running service. It returns the image with an ImageInUseError when
// sessions need the current one. It reads the journal again under the setup
// lock, so a sproozi init that wrote it while the image was resolved keeps
// its changes.
func PrepareImage(ctx context.Context, l Layout, request ImageRequest, executable string) (Image, error) {
	inst, err := LoadInstallation(l)
	if err != nil {
		return Image{}, err
	}
	docker, err := DiscoverDocker(ctx, l.DockerCLI())
	if err != nil {
		return Image{}, err
	}
	var image Image
	if inst.Image.matches(request) && VerifyImage(ctx, docker, *inst.Image) == nil {
		image = *inst.Image
	} else if image, err = ResolveImage(ctx, docker, inst.ID, request); err != nil {
		return Image{}, err
	}
	return image, adoptImage(ctx, l, inst.ID, image, executable)
}

// adoptImage makes image, resolved for the installation id, that
// installation's image, and restarts a service that ran without it.
func adoptImage(ctx context.Context, l Layout, id string, image Image, executable string) error {
	unlock, err := l.lock()
	if err != nil {
		return err
	}
	defer unlock()
	inst, err := LoadInstallation(l)
	if err != nil {
		return err
	}
	if inst.ID != id {
		return fail("image", fmt.Errorf("installation %s replaced %s while the image was prepared", inst.ID, id),
			"run sproozi images prepare again")
	}
	restart, err := changeImage(ctx, l, &inst, image, executable)
	if err != nil || !restart {
		return err
	}
	c, err := home.ReadConfig(l.Config())
	if err != nil {
		return err
	}
	if _, err = RestartIdle(ctx, l, c, executable); err == nil {
		_, err = StartService(ctx, l, c, executable, startTimeout)
	}
	return err
}

// prepareImage settles the installation's image: the one --image or --build
// asks for, the one of the CLI's own release when the recorded one came from
// another release, or the recorded one, restored if Docker no longer has it.
// When sessions need the current image, one that was asked for is refused,
// and otherwise setup keeps the current one.
func (i *installer) prepareImage(ctx context.Context) error {
	request := i.o.Image
	request.Progress = i.o.Progress
	requested := request.Reference != "" || request.BuildSource != ""
	recorded := i.inst.Image
	if recorded == nil {
		image, err := ResolveImage(ctx, i.docker, i.inst.ID, request)
		if err != nil {
			return err
		}
		i.inst.Image = &image
		i.step("Native image %s (%s)", image.ID, image.Source)
		return i.save("image")
	}
	another := requested && !recorded.matches(request) || !requested && ReleaseImageChange(i.inst) != ""
	if another {
		// Ask before pulling an image that could not be used.
		err := checkImageFree(ctx, i.l, i.inst)
		if used, ok := errors.AsType[*ImageInUseError](err); ok && !requested {
			another = false
			i.step("This release of sproozi has another agent image, %s, not used yet: %v. To change to it, %s", ReleaseImage(), used, used.Next())
		} else if err != nil {
			return err
		}
	}
	image, err := *recorded, error(nil)
	switch {
	case another:
		image, err = ResolveImage(ctx, i.docker, i.inst.ID, request)
	case VerifyImage(ctx, i.docker, *recorded) == nil:
	case pinnedReference.MatchString(recorded.Reference):
		image, err = ResolveImage(ctx, i.docker, i.inst.ID, ImageRequest{Reference: recorded.Reference, Progress: request.Progress})
		image.Source = recorded.Source
	default:
		image, err = ResolveImage(ctx, i.docker, i.inst.ID, request)
	}
	if err != nil {
		return err
	}
	i.restart, err = changeImage(ctx, i.l, &i.inst, image, i.o.Executable)
	if used, ok := errors.AsType[*ImageInUseError](err); ok && !requested {
		// Sessions keep the image they need, if Docker still has it.
		if VerifyImage(ctx, i.docker, *i.inst.Image) != nil {
			return fail("image", fmt.Errorf("%w, and Docker no longer has that image, %s", used, used.Image), used.Next())
		}
		i.step("%v, so it stays in use", used)
		err = nil
	}
	if err != nil {
		return err
	}
	i.step("Native image %s (%s)", i.inst.Image.ID, i.inst.Image.Source)
	return i.save("image")
}
