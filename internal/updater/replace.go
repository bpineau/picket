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
	if now.Name != "/"+name || !now.State.Running || now.Image != old.Image {
		return false, errors.New("container changed during pull")
	}
	body, err := recreate.Derive(now, oldImage)
	if err != nil {
		return false, err
	}

	var newID string
	fail := func(step string, err error) (bool, error) {
		err = fmt.Errorf("%s: %w", step, err)
		undo := u.restore(ctx, name, old.ID, newID, step, self)
		if undo != nil {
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
	if newID, err = u.docker.Create(ctx, name, oldImage.Platform(), body); err != nil {
		return fail("create", err)
	}
	// The image can be retagged between the pull and the create: never start
	// a container that does not run the image that was just pulled.
	created, err := u.docker.Inspect(ctx, newID)
	if err == nil && (created.ID != newID || created.Image != fresh.ID || created.Name != "/"+name) {
		err = errors.New("created container does not run the pulled image under the watched name")
	}
	if err != nil {
		return fail("create", err)
	}

	u.step(name, "start")
	if err := u.docker.Start(ctx, newID); err != nil && (!self || !u.isRunning(ctx, newID)) {
		// A successor that runs despite the error may already be taking
		// over: deleting it now could leave no picket at all.
		return fail("start", err)
	}

	u.step(name, "verify")
	if self {
		// On success the successor deletes this container, ending this
		// process; awaitTakeover returns only on TERM or on failure.
		if err := u.awaitTakeover(ctx, name, image, newID, created.Config); err != nil {
			return fail("verify", err)
		}
		return false, nil
	}
	if err := u.prove(ctx, newID, created.Config); err != nil {
		return fail("verify", err)
	}

	u.updated(name, image, from, to, fresh, started)
	p := cleanup{old.ID, old.Image, newID}
	if err := u.clean(ctx, name, &p); err != nil {
		u.pending[name] = p
		return true, err
	}
	return true, nil
}

func (u *Updater) step(name, step string) {
	u.log.Info("recreate", "container", name, "step", step)
}

// isRunning reports whether container id is known to be running.
func (u *Updater) isRunning(ctx context.Context, id string) bool {
	c, err := u.docker.Inspect(ctx, id)
	return err == nil && c.State.Running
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
		err := u.docker.Remove(ctx, newID, true)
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

// clean deletes the old container, once its replacement still holds the
// watched name, then the old image unless another container uses it.
func (u *Updater) clean(ctx context.Context, name string, p *cleanup) error {
	if p.oldID != "" {
		current, err := u.docker.Inspect(ctx, name)
		if err != nil {
			return err
		}
		if current.ID != p.newID || !current.State.Running {
			return errors.New("replacement changed before cleanup")
		}
		err = u.docker.Remove(ctx, p.oldID, false)
		if err != nil && !errors.Is(err, dockerapi.Status(http.StatusNotFound)) {
			return err
		}
		p.oldID = ""
	}
	err := u.docker.RemoveImage(ctx, p.oldImage)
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
func (u *Updater) prove(ctx context.Context, id string, config *recreate.Config) error {
	health := config.HasHealthcheck()
	wait := u.Settle
	if health {
		wait = u.HealthTimeout
	}
	deadline := time.Now().Add(wait)
	late := errors.New("replacement not healthy before the deadline")
	var run string // StartedAt of the first observation
	for {
		limit := time.Now().Add(5 * time.Second)
		if health {
			if !time.Now().Before(deadline) {
				return late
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
			return late
		case err != nil:
			return err
		case !c.State.Running:
			return errors.New("replacement exited")
		case health && c.Healthy():
			return nil
		case !health && (c.RestartCount != 0 || (run != "" && c.State.StartedAt != run)):
			return errors.New("replacement restarted")
		case !health && !c.Active():
			return errors.New("replacement paused or restarting")
		}
		if run == "" {
			run = c.State.StartedAt
		}
		remaining := time.Until(deadline)
		if !health && remaining <= 0 {
			return nil
		}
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
			return ctx.Err()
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
	for {
		select {
		case <-u.term:
			// Retire once the successor is proven: at its start, it deletes
			// this container even after this process has exited.
			u.stopping = true
			return u.prove(ctx, id, config)
		case <-time.After(u.Settle):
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
	if predecessorID == self.ID || old.Name != "/"+name+recoverySuffix || old.Config.Image != self.Config.Image {
		return errors.New("ambiguous self-update recovery container")
	}
	started := time.Now()
	ref, err := registry.Parse(self.Config.Image)
	if err != nil {
		return err
	}
	previous, err := u.docker.Image(ctx, old.Image)
	if err != nil {
		return err
	}
	fresh, err := u.docker.Image(ctx, self.Image)
	if err != nil {
		return err
	}
	to := ref.LocalDigest(fresh.RepoDigests)
	if to == "" {
		return errors.New("cannot identify a unique successor digest")
	}
	if err := u.prove(ctx, self.ID, self.Config); err != nil {
		return err
	}
	// The proof can take minutes: check again that the predecessor is still
	// the recovery copy, not a container the operator restored meanwhile.
	if again, err := u.docker.Inspect(ctx, predecessorID); err != nil || again.Name != old.Name {
		return errors.Join(errors.New("predecessor changed during the successor's proof"), err)
	}
	u.log.Info("leftover", "container", name+recoverySuffix, "action", "remove predecessor")
	if err := u.docker.Remove(ctx, predecessorID, true); err != nil {
		return err
	}
	u.updated(name, self.Config.Image, ref.LocalDigest(previous.RepoDigests), to, fresh, started)
	p := cleanup{oldImage: old.Image, newID: self.ID}
	if err := u.clean(ctx, name, &p); err != nil {
		u.pending[name] = p
		return err
	}
	return nil
}
