package updater

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bpineau/picket/internal/dockerapi"
	"github.com/bpineau/picket/internal/recreate"
	"github.com/bpineau/picket/internal/registry"
)

// replace swaps the running container old, which runs oldImage, for one that
// runs fresh, and rolls back on any failure. It reports whether the swap
// happened; to is the manifest digest being deployed.
//
// The old container is never deleted before its replacement is proven up:
// until then it is only stopped and renamed to <name>-picket-old. When picket
// replaces its own container it does not stop it, since it could not then
// create its successor: the successor deletes it instead (see takeover).
func (u *Updater) replace(ctx context.Context, name string, old recreate.Container,
	oldImage, fresh recreate.Image, from, to string) (bool, error) {
	started := time.Now()
	image := old.Config.Image
	self := old.ID == u.SelfID

	// The pull can be long: go on only if the container inspected before it
	// still runs the same image under the watched name, and derive the
	// replacement from this last inspect, so that a change the operator made
	// meanwhile (a memory limit, a network) is kept.
	now, err := u.docker.Inspect(ctx, old.ID)
	if err != nil {
		return false, err
	}
	if runOf(now) != runOf(old) || now.Name != "/"+name || !now.Active() || now.Image != old.Image {
		return false, errors.New("container changed during pull")
	}
	body, err := recreate.Derive(now, oldImage)
	if err != nil {
		return false, err
	}
	// Once mutation starts, finish or roll back regardless of TERM.
	ctx = context.Background()

	var newID string
	fail := func(step string, err error) (bool, error) {
		err = fmt.Errorf("%s: %w", step, err)
		undo := u.restore(ctx, name, old.ID, newID, step, self)
		if undo != nil {
			if self {
				// A successor may take over at any time. Run the startup
				// ownership check again before touching another target.
				u.ready = false
			}
			err = fmt.Errorf("%w; rollback: %w", err, undo)
		}
		u.blocked[name] = block{to, time.Now(), err}
		u.log.Error("rolled back", "container", name, "image", image, "to", to,
			"step", step, "restored", undo == nil, "error", err)
		return false, err
	}

	if !self {
		u.step(name, "stop")
		if err := u.stop(ctx, name, now); err != nil {
			return false, err
		}
	}
	u.step(name, "rename")
	if err := u.docker.Rename(ctx, old.ID, name+recoverySuffix); err != nil {
		return fail("rename", err)
	}

	u.step(name, "create")
	if newID, err = u.docker.Create(ctx, name, oldImage.PlatformName(), body); err != nil {
		return fail("create", err)
	}
	if newID == old.ID {
		newID = "" // The reply cannot identify a replacement to remove.
		return fail("create", errors.New("create returned the original container ID"))
	}
	// The image can be retagged between the pull and the create: never start
	// a container that does not run the image that was just pulled.
	created, err := u.docker.Inspect(ctx, newID)
	if err == nil && (created.ID != newID || created.ManifestID() != fresh.ManifestID() || created.Name != "/"+name) {
		err = errors.New("created container does not run the pulled image under the watched name")
	}
	if err != nil {
		return fail("create", err)
	}

	u.step(name, "start")
	startErr := u.docker.Start(ctx, newID)
	if startErr != nil {
		if !self {
			return fail("start", startErr)
		}
		u.report(name, image, startErr)
	}

	u.step(name, "verify")
	if self {
		// On success the successor deletes this container, ending this
		// process; awaitTakeover returns only on TERM or on failure.
		if err := u.awaitTakeover(ctx, name, image, newID, created.Config); err != nil {
			if startErr != nil {
				return fail("start", errors.Join(startErr, err))
			}
			return fail("verify", err)
		}
		return false, nil
	}
	proven, err := u.prove(ctx, newID, created.Config)
	if err != nil {
		return fail("verify", err)
	}

	u.updated(name, image, from, to, fresh, started)
	u.pending[name] = cleanup{old.ID, old.Image, platformOf(old, oldImage), proven}
	return true, u.finishCleanup(ctx, name)
}

func (u *Updater) step(name, step string) {
	u.log.Info("recreate", "container", name, "step", step)
}

// stopObservation is a polling budget, not a guarantee of when the process
// will exit. An unlimited daemon timeout must not hold up other targets.
func stopObservation(timeout *int) time.Duration {
	seconds := 10
	if timeout != nil && *timeout >= 0 {
		seconds = min(*timeout, 300)
	}
	return time.Duration(seconds+5) * time.Second
}

// stop lets Docker use the configured stop timeout, including an unlimited
// one. If the reply is lost, briefly look for a confirmed exit of the same
// run. The observation deadline only bounds our wait; Docker may still act.
func (u *Updater) stop(ctx context.Context, name string, old recreate.Container) error {
	err := u.docker.Stop(ctx, old.ID)
	if err == nil {
		delete(u.unconfirmed, name)
		return nil
	}
	if status, ok := errors.AsType[dockerapi.Status](err); ok && status < 500 {
		return err // includes 304: already stopped
	}

	run := runOf(old)
	u.unconfirmed[name] = run
	watch, cancel := context.WithTimeout(ctx, stopObservation(old.Config.StopTimeout))
	defer cancel()
	for {
		c, inspectErr := u.docker.Inspect(watch, old.ID)
		if inspectErr == nil {
			if runOf(c) != run || c.Name != "/"+name {
				return fmt.Errorf("container changed during stop: %w", err)
			}
			if !c.State.Running {
				delete(u.unconfirmed, name)
				return nil
			}
		}
		select {
		case <-watch.Done():
			return fmt.Errorf("stop unconfirmed: %w", errors.Join(err, inspectErr, watch.Err()))
		case <-time.After(time.Second):
		}
	}
}

// restore undoes a partial replacement: it deletes the replacement, gives the
// old container its name back and starts it again (unless it is picket's own,
// which never stopped). If the replacement cannot be deleted, the old
// container stays stopped under its recovery name, so that two containers
// never write the same volumes at once.
func (u *Updater) restore(ctx context.Context, name, oldID, newID, step string, self bool) error {
	if newID != "" {
		// A live successor may already have asked Docker to remove us.
		// Let Docker check that it is stopped as part of the removal.
		err := u.docker.Remove(ctx, newID, !self)
		if err != nil && !errors.Is(err, dockerapi.Status(http.StatusNotFound)) {
			return fmt.Errorf("remove replacement: %w (old container left for manual recovery)", err)
		}
	}
	renameBack := true
	if step == "rename" {
		c, err := u.docker.Inspect(ctx, oldID)
		switch {
		case err != nil:
			// The rename may have happened. Try to restore the name by ID.
		case c.Name == "/"+name:
			renameBack = false
		case c.Name != "/"+name+recoverySuffix:
			return errors.New("old container has another name; inspect manually")
		}
	}
	if renameBack {
		if err := u.docker.Rename(ctx, oldID, name); err != nil {
			// A lost reply is safe to proceed past only under the original name.
			c, inspectErr := u.docker.Inspect(ctx, oldID)
			if inspectErr != nil || c.Name != "/"+name {
				return fmt.Errorf("restore name: %w", errors.Join(err, inspectErr))
			}
		}
	}
	if !self {
		if err := u.docker.Start(ctx, oldID); err != nil {
			return fmt.Errorf("restart: %w", err)
		}
	}
	return nil
}

func (u *Updater) updated(name, image, from, to string, fresh recreate.Image, started time.Time) {
	revision := fresh.Config.Labels["org.opencontainers.image.revision"]
	u.log.Info("updated", "container", name, "image", image, "from", from, "to", to,
		"revision", revision, "duration", time.Since(started))
}

// checkReplacement confirms the proven run still serves the watched name.
func (u *Updater) checkReplacement(ctx context.Context, name string, proven containerRun) error {
	c, err := u.docker.Inspect(ctx, name)
	if err != nil {
		return err
	}
	if c.Name != "/"+name || runOf(c) != proven {
		return errReplacementChanged
	}
	if !c.Active() || (c.Config.HasHealthcheck() && !c.Healthy()) {
		return errors.New("replacement is no longer ready")
	}
	return nil
}

var errReplacementChanged = errors.New("replacement changed before cleanup; inspect manually")

// clean deletes the old container, once its replacement still holds the
// watched name, then the old image unless another container or tag uses it.
func (u *Updater) clean(ctx context.Context, name string, p *cleanup) error {
	if p.oldID != "" {
		if err := u.checkReplacement(ctx, name, p.proven); err != nil {
			return err
		}
		if err := u.docker.Remove(ctx, p.oldID, false); err != nil && !errors.Is(err, dockerapi.Status(http.StatusNotFound)) {
			return err
		}
		p.oldID = ""
	}
	img, err := u.docker.Image(ctx, p.oldImage, p.oldPlatform)
	if err == nil && len(img.RepoTags) > 0 {
		u.log.Info("image kept", "container", name, "image", p.oldImage, "reason", "tagged")
		return nil
	}
	if err == nil {
		err = u.docker.RemoveImage(ctx, p.oldImage)
	}
	switch {
	case errors.Is(err, dockerapi.Status(http.StatusConflict)):
		u.log.Info("image kept", "container", name, "image", p.oldImage, "reason", "Docker HTTP 409")
		return nil
	case errors.Is(err, dockerapi.Status(http.StatusNotFound)):
		return nil // already gone
	}
	return err
}

// prove waits until a new container is up: healthy before HealthTimeout when
// it has a healthcheck, otherwise active (running, neither paused nor
// restarting) in one and the same run for the whole Settle period. A
// container that stops fails at once, and a health report that arrives after
// the deadline does not count.
func (u *Updater) prove(ctx context.Context, id string, config *recreate.Config) (containerRun, error) {
	health := config.HasHealthcheck()
	wait := u.Settle
	if health {
		wait = u.HealthTimeout
	}
	deadline := time.Now().Add(wait)
	late := errors.New("replacement not healthy before the deadline")
	var first containerRun
	for {
		limit := time.Now().Add(5 * time.Second)
		if health {
			if !time.Now().Before(deadline) {
				return containerRun{}, late
			}
			if deadline.Before(limit) {
				limit = deadline
			}
		}
		probe, cancel := context.WithDeadline(ctx, limit)
		c, err := u.docker.Inspect(probe, id)
		cancel()
		switch {
		case health && !time.Now().Before(deadline):
			return containerRun{}, late
		case err != nil:
			return containerRun{}, err
		case c.ID != id:
			return containerRun{}, errors.New("inspect returned another container")
		case !c.State.Running:
			return containerRun{}, errors.New("replacement exited")
		case health && c.Healthy():
			return runOf(c), nil
		case !health && (c.RestartCount != 0 || (first.id != "" && runOf(c) != first)):
			return containerRun{}, errors.New("replacement restarted")
		case !health && !c.Active():
			return containerRun{}, errors.New("replacement paused or restarting")
		}
		if !health && first.id == "" {
			first = runOf(c)
			deadline = time.Now().Add(wait)
		} else if !health && !time.Now().Before(deadline) {
			return first, nil
		}
		remaining := time.Until(deadline)
		delay := min(time.Second, remaining)
		if health {
			// Leave time for one more inspect before the deadline, even
			// when the entire health timeout is shorter than a poll interval.
			finalWindow := min(100*time.Millisecond, wait/4)
			if remaining > finalWindow {
				delay = min(delay, remaining-finalWindow)
			}
		}
		select {
		case <-ctx.Done():
			return containerRun{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// awaitTakeover waits, as the predecessor in a self-update, for the successor
// to delete this container, which is how a self-update succeeds. It returns an
// error, for a rollback, only once the successor has exited, restarted,
// disappeared or stayed unhealthy past HealthTimeout: a successor that still
// runs may be about to delete this container, so waiting long is not a reason
// to delete it. A lasting wait is logged once per Interval.
func (u *Updater) awaitTakeover(ctx context.Context, name, image, id string, config *recreate.Config) error {
	health := config.HasHealthcheck()
	deadline := time.Now().Add(u.HealthTimeout)
	reported := time.Now()
	delay := u.Settle
	done, stopping := u.done, false
	for {
		select {
		case <-done:
			// Retire once the successor is proven: at its start, it deletes
			// this container even after this process has exited.
			stopping, done = true, nil
			delay = min(delay, time.Second)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if stopping {
			if _, err := u.prove(ctx, id, config); err == nil {
				return nil
			}
		}
		c, err := u.docker.Inspect(ctx, id)
		switch {
		case errors.Is(err, dockerapi.Status(http.StatusNotFound)):
			return errors.New("successor disappeared")
		case err != nil:
			// Transient: keep waiting.
		case !c.State.Running || (!health && c.RestartCount != 0):
			return errors.New("successor exited or restarted")
		case health && time.Now().After(deadline) && !c.Healthy():
			return errors.New("successor is unhealthy")
		}
		if time.Since(reported) >= u.Interval {
			reported = time.Now()
			wait := errors.Join(errors.New("successor has not taken over yet"), err)
			u.log.Error("error", "container", name, "image", image, "error", wait)
		}
	}
}

// takeover completes a self-update as the successor: once it has proven
// itself, it deletes its predecessor, which still runs under the recovery
// name, and reports the update.
func (u *Updater) takeover(ctx context.Context, name string, self recreate.Container, predecessorID string) error {
	old, err := u.docker.Inspect(ctx, predecessorID)
	if err != nil {
		return err
	}
	if old.ID != predecessorID || predecessorID == self.ID || old.Name != "/"+name+recoverySuffix || old.Config.Image != self.Config.Image {
		return errors.New("ambiguous self-update recovery container")
	}
	started := time.Now()
	ref, err := registry.Parse(self.Config.Image)
	if err != nil {
		return err
	}
	previous, err := u.docker.ContainerImage(ctx, old)
	if err != nil {
		return err
	}
	fresh, err := u.docker.ContainerImage(ctx, self)
	if err != nil {
		return err
	}
	to := ref.LocalDigest(fresh.RepoDigests)
	if to == "" {
		return errors.New("cannot identify a unique successor digest")
	}
	proven, err := u.prove(ctx, self.ID, self.Config)
	if err != nil {
		return err
	}
	// The proof can take minutes: check again that the predecessor is still
	// the recovery copy, not a container the operator restored meanwhile.
	if again, err := u.docker.Inspect(ctx, predecessorID); err != nil || again.Name != old.Name || runOf(again) != runOf(old) {
		return errors.Join(errors.New("predecessor changed during the successor's proof"), err)
	}
	if err := u.checkReplacement(ctx, name, proven); err != nil {
		return err
	}
	u.log.Info("leftover", "container", name+recoverySuffix, "action", "remove predecessor")
	if err := u.docker.Remove(ctx, predecessorID, true); err != nil {
		return err
	}
	u.updated(name, self.Config.Image, ref.LocalDigest(previous.RepoDigests), to, fresh, started)
	u.pending[name] = cleanup{oldImage: old.Image, oldPlatform: platformOf(old, previous)}
	return u.finishCleanup(ctx, name)
}
