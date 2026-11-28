// Package updater processes the operator's names sequentially. All destructive
// calls use inspected IDs. Recovery names are reserved for a single transaction.
package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/bpineau/picket/internal/credentials"
	"github.com/bpineau/picket/internal/dockerapi"
	"github.com/bpineau/picket/internal/recreate"
	"github.com/bpineau/picket/internal/registry"
)

// Options contains the operator's selection, delays and run mode.
type Options struct {
	Names                           []string
	Config, SelfID                  string
	Interval, HealthTimeout, Settle time.Duration
	Once, DryRun                    bool
}

type block struct {
	digest string
	since  time.Time
	err    error
}
type cleanup struct{ old, oldImage, newID string }

// Updater owns transient state for the lifetime of one process.
type Updater struct {
	Options
	docker         *dockerapi.Client
	registry       *registry.Client
	log            *slog.Logger
	ready          bool
	term           <-chan os.Signal
	stopping       bool
	failed, pinned map[string]bool
	blocked        map[string]block
	pending        map[string]cleanup
}

// New constructs an updater without contacting the registry or daemon.
func New(o Options, d *dockerapi.Client, r *registry.Client, l *slog.Logger) *Updater {
	return &Updater{Options: o, docker: d, registry: r, log: l, failed: map[string]bool{}, pinned: map[string]bool{}, blocked: map[string]block{}, pending: map[string]cleanup{}}
}

var mountID = regexp.MustCompile(`/containers/([a-f0-9]{64})/`)

// SelfID finds Docker's container ID in bind mount roots, including userns-remap.
func SelfID(r io.Reader) (string, error) {
	const limit = 4 << 20
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(b) > limit {
		return "", errors.New("cannot read mountinfo")
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && (f[4] == "/etc/hostname" || f[4] == "/etc/resolv.conf" || f[4] == "/etc/hosts") {
			if m := mountID.FindStringSubmatch(f[3]); m != nil {
				return m[1], nil
			}
		}
	}
	return "", nil
}

func (u *Updater) report(name, image string, err error) {
	if err != nil {
		u.failed[name] = true
		u.log.Error("error", "container", name, "image", image, "error", err)
	} else if u.failed[name] {
		delete(u.failed, name)
		u.log.Info("error cleared", "container", name)
	}
}

// Run starts immediately. Termination is observed between transactions;
// a HUP received during one schedules an immediate cycle and unblocks digests.
func (u *Updater) Run(term, hup <-chan os.Signal) int {
	u.term = term
	for {
		n, updates, failures := 0, 0, 0
		ctx := context.Background()
		if !u.ready {
			err := u.prepare(ctx)
			u.report("", "", err)
			if err != nil {
				failures++
				if errors.Is(err, credentials.ErrHelper) {
					u.summary(n, updates, failures)
					return 2
				}
			} else {
				u.ready = true
			}
		}

		if u.ready {
			for _, name := range u.Names {
				select {
				case <-term:
					u.stopping = true
				default:
				}
				if u.stopping {
					break
				}
				image, changed, err := u.check(ctx, name)
				n++
				if changed {
					updates++
				}
				if err != nil {
					failures++
				}
				u.report(name, image, err)
			}
		}
		u.summary(n, updates, failures)
		if u.stopping {
			return 0
		}
		if u.Once {
			if failures != 0 {
				return 1
			}
			return 0
		}
		select {
		case <-term:
			return 0
		case <-hup:
			clear(u.blocked)
		case <-time.After(u.Interval):
		}
	}
}

func (u *Updater) summary(n, updated, failed int) {
	u.log.Info("cycle", "checked", n, "updated", updated, "failed", failed, "next", time.Now().Add(u.Interval))
}

func (u *Updater) prepare(ctx context.Context) error {
	if u.SelfID == "" {
		if f, e := os.Open("/proc/self/mountinfo"); e == nil {
			id, err := SelfID(f)
			f.Close()
			if err != nil {
				return err
			}
			u.SelfID = id
		}
		if _, err := os.Stat("/.dockerenv"); err == nil && u.SelfID == "" {
			return errors.New("cannot identify own Docker container")
		}
	}
	if err := u.docker.Check(ctx); err != nil {
		return err
	}
	// Reject a known helper before changing any watched container.
	for _, name := range u.Names {
		c, err := u.docker.Inspect(ctx, name)
		if err != nil {
			continue
		}
		r, err := registry.Parse(c.Config.Image)
		if err != nil || r.Digest != "" {
			continue
		}
		if _, err = credentials.Lookup(u.Config, r.Host); errors.Is(err, credentials.ErrHelper) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if u.SelfID == "" {
		return nil
	}
	self, err := u.docker.Inspect(ctx, u.SelfID)
	if err != nil {
		return err
	}
	for _, name := range u.Names {
		if self.Name == "/"+name+"-picket-old" {
			u.log.Warn("leftover", "container", name+"-picket-old", "action", "inspect manually")
			return errors.New("predecessor restarted under its recovery name")
		}
		if self.Name != "/"+name {
			continue
		}
		ids, err := u.docker.Leftovers(ctx, name+"-picket-old")
		if err != nil {
			return err
		}
		if len(ids) == 0 || u.DryRun {
			return nil
		}
		return u.takeover(ctx, name, self, ids[0])
	}
	return nil
}

func (u *Updater) check(ctx context.Context, name string) (string, bool, error) {
	if p, ok := u.pending[name]; ok {
		if err := u.clean(ctx, name, &p); err != nil {
			u.pending[name] = p
			return "", false, err
		}
		delete(u.pending, name)
	}
	ids, err := u.docker.Leftovers(ctx, name+"-picket-old")
	if err != nil {
		return "", false, err
	}
	if len(ids) > 0 {
		u.log.Warn("leftover", "container", name+"-picket-old", "action", "inspect manually")
		if b, ok := u.blocked[name]; ok {
			u.logBlock(name, "", b)
		}
		return "", false, errors.New("recovery container requires operator attention")
	}
	c, err := u.docker.Inspect(ctx, name)
	if err != nil {
		return "", false, err
	}
	if c.Name != "/"+name {
		return "", false, errors.New("watched name changed during inspect")
	}
	image := c.Config.Image
	ref, err := registry.Parse(image)
	if err != nil {
		return "", false, err
	}
	if ref.Digest != "" {
		if !u.pinned[name] {
			u.log.Info("pinned", "container", name, "image", image)
			u.pinned[name] = true
		}
		return image, false, nil
	}
	delete(u.pinned, name)
	if !c.State.Running {
		if b, ok := u.blocked[name]; ok {
			u.logBlock(name, image, b)
			return image, false, b.err
		}
		return image, false, nil
	}
	old, err := u.docker.Image(ctx, c.Image)
	if err != nil {
		return image, false, err
	}
	login, err := credentials.Lookup(u.Config, ref.Host)
	if err != nil {
		return image, false, err
	}
	remote, err := u.registry.Resolve(ctx, ref, login)
	if err != nil {
		return image, false, err
	}
	if err = u.blockedDigest(name, image, remote.Digest); err != nil {
		return image, false, err
	}
	if registry.ContainsDigest(old.RepoDigests, remote.Digest) {
		delete(u.blocked, name)
		return image, false, nil
	}
	from := ref.LocalDigest(old.RepoDigests)
	u.log.Info("update available", "container", name, "image", image, "from", from, "to", remote.Digest)
	if u.DryRun {
		return image, false, nil
	}
	err = u.docker.Pull(ctx, ref.Repository(), ref.Tag, remote.PullAuth(ref.Host))
	if err != nil {
		return image, false, err
	}
	fresh, err := u.docker.Image(ctx, image)
	if err != nil {
		return image, false, err
	}
	to := ref.LocalDigest(fresh.RepoDigests)
	if to == "" {
		return image, false, errors.New("pulled image has no digest for repository")
	}
	if fresh.ID == old.ID && registry.ContainsDigest(old.RepoDigests, to) {
		return image, false, nil
	}
	if err = u.blockedDigest(name, image, to); err != nil {
		return image, false, err
	}
	delete(u.blocked, name)
	body, err := recreate.Derive(c, old)
	if err != nil {
		return image, false, err
	}
	return u.replace(ctx, name, c, fresh, body, from, to)
}

func (u *Updater) logBlock(name, image string, b block) {
	u.log.Warn("blocked", "container", name, "image", image, "to", b.digest, "since", b.since, "error", b.err)
}
func (u *Updater) blockedDigest(name, image, d string) error {
	if b, ok := u.blocked[name]; ok && b.digest == d {
		u.logBlock(name, image, b)
		return b.err
	}
	return nil
}
