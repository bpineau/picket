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

// replace swaps the running container old for one created from body, which
// must run the image fresh, and rolls back on any failure. It reports whether
// the swap happened; to is the manifest digest being deployed.
//
// The old container is never deleted before its replacement is proven up:
// until then it is only stopped and renamed to <name>-picket-old. When picket
// replaces its own container it does not stop it, since it could not then
// create its successor: the successor deletes it instead (see takeover).
func (u *Updater) replace(ctx context.Context, name string, old recreate.Container,
	fresh recreate.Image, body []byte, from, to string) (bool, error) {
	started := time.Now()
	image := old.Config.Image
	self := old.ID == u.SelfID

	// The pull can be long: go on only if the container inspected before it
	// still runs under the watched name.
	now, err := u.docker.Inspect(ctx, old.ID)
	if err != nil {
		return false, err
	}
	if now.Name != "/"+name || !now.State.Running {
		return false, errors.New("container changed during pull")
	}

	var newID string
	renamed := false
	fail := func(step string, err error) (bool, error) {
		err = fmt.Errorf("%s: %w", step, err)
		undo := u.restore(ctx, name, old.ID, newID, renamed, self)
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
		if err := u.stop(ctx, old.ID); err != nil {
			if errors.Is(err, errNothingDone) {
				return false, err // nothing to undo: retried at the next cycle
			}
			return fail("stop", err)
		}
	}
	u.step(name, "rename")
	if err := u.docker.Rename(ctx, old.ID, name+recoverySuffix); err != nil {
		// The reply can be lost after the rename took effect. When that cannot
		// be checked, undo it anyway: renaming back then fails, which reports
		// the restoration as unverified.
		now, inspectErr := u.docker.Inspect(ctx, old.ID)
		renamed = inspectErr != nil || now.Name == "/"+name+recoverySuffix
		return fail("rename", err)
	}
	renamed = true

	u.step(name, "create")
	if newID, err = u.docker.Create(ctx, name, body); err != nil {
		return fail("create", err)
	}
	// The image can be retagged between the pull and the create: never start
	// a container that does not run the image that was just pulled.
	created, err := u.docker.Inspect(ctx, newID)
	if err == nil && (created.Image != fresh.ID || created.Name != "/"+name) {
		err = errors.New("created container does not run the pulled image under the watched name")
	}
	if err != nil {
		return fail("create", err)
	}

	u.step(name, "start")
	if err := u.docker.Start(ctx, newID); err != nil {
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

// errNothingDone reports a failed stop that changed nothing to undo.
var errNothingDone = errors.New("nothing changed")

// stop stops the old container. A failed stop is checked against the
// container's state: still running means nothing happened, and the update is
// retried at the next cycle; stopped means the reply was lost after the stop
// took effect, and the replacement goes on. A container that was already
// stopped (304) was stopped by someone else since the check: picket leaves it
// stopped rather than start it again.
func (u *Updater) stop(ctx context.Context, id string) error {
	err := u.docker.Stop(ctx, id)
	if err == nil {
		return nil
	}
	if errors.Is(err, dockerapi.Status(http.StatusNotModified)) {
		return fmt.Errorf("%w: %w", errNothingDone, errors.New("stopped by another client during the update"))
	}
	c, inspectErr := u.docker.Inspect(ctx, id)
	switch {
	case inspectErr != nil:
		return errors.Join(err, inspectErr)
	case c.State.Running:
		return fmt.Errorf("%w: %w", errNothingDone, err)
	default:
		return nil
	}
}

// restore undoes a partial replacement: it deletes the replacement, gives the
// old container its name back and starts it again (unless it is picket's own,
// which never stopped). If the replacement cannot be deleted, the old
// container stays stopped under its recovery name, so that two containers
// never write the same volumes at once.
func (u *Updater) restore(ctx context.Context, name, oldID, newID string, renamed, self bool) error {
	if newID != "" {
		err := u.docker.Remove(ctx, newID, true)
		if err != nil && !errors.Is(err, dockerapi.Status(http.StatusNotFound)) {
			return fmt.Errorf("remove replacement: %w (old container left for manual recovery)", err)
		}
	}
	var errs []error
	if renamed {
		if err := u.docker.Rename(ctx, oldID, name); err != nil {
			errs = append(errs, fmt.Errorf("restore name: %w", err))
		}
	}
	if !self {
		if err := u.docker.Start(ctx, oldID); err != nil {
			errs = append(errs, fmt.Errorf("restart: %w", err))
		}
	}
	return errors.Join(errs...)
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
		u.log.Info("image kept", "container", name, "image", p.oldImage, "reason", "used by another container")
		return nil
	case errors.Is(err, dockerapi.Status(http.StatusNotFound)):
		return nil // already gone
	}
	return err
}

// prove waits until a new container is up: healthy before HealthTimeout when
// it has a healthcheck, otherwise running without a restart for the whole
// Settle period. A container that stops fails at once, and a health report
// that arrives after the deadline does not count.
func (u *Updater) prove(ctx context.Context, id string, config *recreate.Config) error {
	health := config.HasHealthcheck()
	wait := u.Settle
	if health {
		wait = u.HealthTimeout
	}
	deadline := time.Now().Add(wait)
	late := errors.New("replacement not healthy before the deadline")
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
		case !health && c.RestartCount != 0:
			return errors.New("replacement restarted")
		}
		remaining := time.Until(deadline)
		if !health && remaining <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(max(0, min(time.Second, remaining))):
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
