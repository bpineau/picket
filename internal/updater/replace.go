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

func (u *Updater) replace(ctx context.Context, name string, old recreate.Container, fresh recreate.Image, body []byte, from, to string) (string, bool, error) {
	image := old.Config.Image
	started := time.Now()
	self := old.ID == u.SelfID
	renamed := false
	var next string
	var created recreate.Container
	step := "stop"
	progress := func(s string) { step = s; u.log.Info("recreate", "container", name, "step", s) }
	// Recheck after a potentially long pull. Use the full ID for every mutation.
	now, err := u.docker.Inspect(ctx, old.ID)
	if err != nil {
		return image, false, err
	}
	if now.Name != "/"+name || !now.State.Running {
		return image, false, errors.New("container changed during pull")
	}
	if !self {
		progress("stop")
		if err = u.docker.Stop(ctx, old.ID); err != nil {
			// A lost response can follow a successful stop.
			state, checkErr := u.docker.Inspect(ctx, old.ID)
			if checkErr == nil && state.Name == "/"+name && !state.State.Running {
				restore := u.docker.Start(ctx, old.ID)
				err = errors.Join(err, restore)
				u.blocked[name] = block{to, time.Now(), err}
				u.log.Error("rolled back", "container", name, "image", image, "to", to, "step", step, "error", err)
			}
			cause := errors.Join(err, checkErr)
			if checkErr != nil || state.Name != "/"+name {
				// Until we can account for the stop, a stopped target needs attention.
				u.blocked[name] = block{to, time.Now(), cause}
			}
			return image, false, cause
		}
	}
	progress("rename")
	err = u.docker.Rename(ctx, old.ID, name+"-picket-old")
	if err != nil {
		state, checkErr := u.docker.Inspect(ctx, old.ID)
		renamed = checkErr == nil && state.Name == "/"+name+"-picket-old"
		err = errors.Join(err, checkErr)
	} else {
		renamed = true
		progress("create")
		next, err = u.docker.Create(ctx, name, body)
	}
	if err == nil {
		// A concurrent retag must not silently deploy a different local image.
		created, err = u.docker.Inspect(ctx, next)
		if err == nil && (created.Image != fresh.ID || created.Name != "/"+name) {
			err = errors.New("created container does not match the requested image and name")
		}
	}
	if err == nil {
		progress("start")
		err = u.docker.Start(ctx, next)
	}
	if err == nil {
		progress("verify")
		if self {
			err = u.awaitTakeover(ctx, name, image, next, created.Config)
			if err == nil {
				return image, false, nil
			}
		} else {
			err = u.prove(ctx, next, created.Config)
		}
	}
	if err != nil {
		cause := fmt.Errorf("%s: %w", step, err)
		// Only remove an ID returned by our create. A name may belong to someone else.
		safeToRestart := true
		if next != "" {
			if e := u.docker.Remove(ctx, next, true); e != nil && !errors.Is(e, dockerapi.Status(404)) {
				cause = fmt.Errorf("%w; remove failed replacement: %v; old container retained for manual recovery", cause, e)
				safeToRestart = false
			}
		}
		if safeToRestart && renamed {
			if e := u.docker.Rename(ctx, old.ID, name); e != nil {
				cause = fmt.Errorf("%w; restore name: %v", cause, e)
			}
		}
		if safeToRestart && !self {
			if e := u.docker.Start(ctx, old.ID); e != nil {
				cause = fmt.Errorf("%w; restart old container: %v", cause, e)
			}
		}
		u.blocked[name] = block{to, time.Now(), cause}
		u.log.Error("rolled back", "container", name, "image", image, "to", to, "step", step, "error", cause)
		return image, false, cause
	}
	u.updated(name, image, from, to, fresh, started)
	p := cleanup{old.ID, old.Image, next}
	if err = u.clean(ctx, name, &p); err != nil {
		u.pending[name] = p
	}
	return image, true, err
}

func (u *Updater) updated(name, image, from, to string, fresh recreate.Image, started time.Time) {
	u.log.Info("updated", "container", name, "image", image, "from", from, "to", to, "revision", fresh.Config.Labels["org.opencontainers.image.revision"], "duration", time.Since(started))
}

func (u *Updater) clean(ctx context.Context, name string, p *cleanup) error {
	if p.old != "" {
		current, err := u.docker.Inspect(ctx, name)
		if err != nil {
			return err
		}
		if current.ID != p.newID || !current.State.Running {
			return errors.New("replacement changed before cleanup")
		}
		if err = u.docker.Remove(ctx, p.old, false); err != nil && !errors.Is(err, dockerapi.Status(404)) {
			return err
		}
		p.old = ""
	}
	err := u.docker.RemoveImage(ctx, p.oldImage)
	if errors.Is(err, dockerapi.Status(http.StatusConflict)) {
		u.log.Warn("error", "container", name, "image", p.oldImage, "error", "old image still in use")
		return nil
	}
	if errors.Is(err, dockerapi.Status(404)) {
		return nil
	}
	return err
}

func (u *Updater) prove(ctx context.Context, id string, config *recreate.Config) error {
	h := config.Healthcheck
	health := h != nil && len(h.Test) > 0 && h.Test[0] != "NONE"
	deadline := time.Now().Add(u.Settle)
	if health {
		deadline = time.Now().Add(u.HealthTimeout)
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	for {
		if health && !time.Now().Before(deadline) {
			return errors.New("health deadline exceeded")
		}
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := u.docker.Inspect(probe, id)
		cancel()
		if health && !time.Now().Before(deadline) {
			return errors.New("health deadline exceeded")
		}
		if err != nil {
			return err
		}
		if health {
			if c.State.Running && c.State.Health != nil && c.State.Health.Status == "healthy" {
				return nil
			}
		} else if !c.State.Running || c.RestartCount != 0 {
			return errors.New("replacement exited or restarted")
		}
		remaining := time.Until(deadline)
		if !health && remaining <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(time.Second, remaining)):
		}
	}
}

// The successor performs the irreversible delete after proving its own state.
// A live successor might be about to do that, so a timeout alone cannot give
// the predecessor permission to delete it.
func (u *Updater) awaitTakeover(ctx context.Context, name, image, id string, config *recreate.Config) error {
	delay := u.Settle
	deadline := time.Now().Add(u.HealthTimeout)
	h := config.Healthcheck
	health := h != nil && len(h.Test) > 0 && h.Test[0] != "NONE"
	for {
		select {
		case <-u.term:
			// On explicit shutdown, retire after proving the successor. Its own
			// startup will remove our reserved container even if we have exited.
			u.stopping = true
			return u.prove(ctx, id, config)
		case <-time.After(delay):
		}
		delay = min(u.Interval, u.Settle)
		c, err := u.docker.Inspect(ctx, id)
		if err == nil && (!c.State.Running || (!health && c.RestartCount != 0)) {
			return errors.New("successor exited or restarted")
		}
		if err == nil && health && time.Now().After(deadline) && (c.State.Health == nil || c.State.Health.Status != "healthy") {
			return errors.New("successor is unhealthy")
		}
		if errors.Is(err, dockerapi.Status(404)) {
			return errors.New("successor disappeared")
		}
		if err == nil {
			err = errors.New("awaiting successor handover")
		}
		u.log.Warn("error", "container", name, "image", image, "error", err)
	}
}

func (u *Updater) takeover(ctx context.Context, name string, self recreate.Container, id string) error {
	old, err := u.docker.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if id == self.ID || old.Name != "/"+name+"-picket-old" || old.Config.Image != self.Config.Image {
		return errors.New("ambiguous self-update recovery container")
	}
	started := time.Now()
	ref, err := registry.Parse(self.Config.Image)
	if err != nil {
		return err
	}
	prev, err := u.docker.Image(ctx, old.Image)
	if err != nil {
		return err
	}
	fresh, err := u.docker.Image(ctx, self.Image)
	if err != nil {
		return err
	}
	to := ref.LocalDigest(fresh.RepoDigests)
	if to == "" {
		return errors.New("no successor digest")
	}
	if err = u.prove(ctx, self.ID, self.Config); err != nil {
		return err
	}
	u.log.Info("leftover", "container", name+"-picket-old", "action", "remove predecessor")
	if err = u.docker.Remove(ctx, id, true); err != nil {
		return err
	}
	u.updated(name, self.Config.Image, ref.LocalDigest(prev.RepoDigests), to, fresh, started)
	p := cleanup{oldImage: old.Image, newID: self.ID}
	if err = u.clean(ctx, name, &p); err != nil {
		u.pending[name] = p
		return err
	}
	return nil
}
