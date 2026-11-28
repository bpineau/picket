// Package updater runs picket's cycle over the operator's containers, one at
// a time. Every mutation names a container by the full ID it inspected, never
// by a name the daemon would resolve again. A name ending in -picket-old is the
// recovery copy of a replacement in progress; outside one, picket only reports
// it, except for the predecessor of its own self-update.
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

const recoverySuffix = "-picket-old"

// Options is the operator's configuration of an Updater.
type Options struct {
	Names           []string // containers to watch, in processing order
	CredentialsFile string   // Docker config.json path; empty for anonymous pulls
	SelfID          string   // own container ID; read from mountinfo when empty
	Interval        time.Duration
	HealthTimeout   time.Duration
	Settle          time.Duration
	Once            bool // run one cycle and return
	DryRun          bool // report available updates, change nothing
}

// block is a digest whose replacement failed. It is not attempted again until
// the tag moves to another digest or the operator sends SIGHUP, since each
// attempt stops a healthy container.
type block struct {
	digest string
	since  time.Time
	err    error
}

// containerRun identifies a single execution of a watched container.
type containerRun struct{ id, startedAt string }

func runOf(c recreate.Container) containerRun { return containerRun{c.ID, c.State.StartedAt} }

// cleanup is what remains to delete after a successful replacement.
type cleanup struct {
	oldID, oldImage string
	proven          containerRun
}

// Updater holds the state of one picket process. It is not safe for
// concurrent use.
type Updater struct {
	Options
	docker   *dockerapi.Client
	registry *registry.Client
	log      *slog.Logger
	term     <-chan os.Signal
	ready    bool // the startup checks passed
	stopping bool // TERM arrived during a self-update handover

	failing     map[string]bool   // containers whose last check failed
	noted       map[string]string // passive state already logged: pinned or stopped
	blocked     map[string]block
	pending     map[string]cleanup
	unconfirmed map[string]containerRun // a stop may still finish for this run
}

// New returns an Updater. It contacts neither the daemon nor a registry.
func New(o Options, d *dockerapi.Client, r *registry.Client, l *slog.Logger) *Updater {
	return &Updater{
		Options:     o,
		docker:      d,
		registry:    r,
		log:         l,
		failing:     map[string]bool{},
		noted:       map[string]string{},
		blocked:     map[string]block{},
		pending:     map[string]cleanup{},
		unconfirmed: map[string]containerRun{},
	}
}

// Run executes a cycle at once, then one per Interval, or at once on SIGHUP,
// which also lifts every block. TERM is honoured between containers; a
// replacement in progress finishes or rolls back first. Run returns the
// process exit status.
func (u *Updater) Run(term, hup <-chan os.Signal) int {
	u.term = term
	for {
		checked, updated, failed := 0, 0, 0
		if !u.ready {
			err := u.prepare(context.Background())
			u.report("", "", err)
			if errors.Is(err, credentials.ErrHelper) {
				// A configuration error: retrying cannot fix it.
				u.summary(0, 0, 1)
				return 2
			}
			u.ready = err == nil
			if err != nil {
				failed++
			}
		}
		if u.ready {
			for _, name := range u.Names {
				if u.stopping || received(term) {
					u.stopping = true
					break
				}
				image, changed, err := u.check(context.Background(), name)
				if _, pending := u.unconfirmed[name]; pending && !errors.Is(err, errLateStop) {
					err = errors.Join(err, errors.New("stop still unconfirmed; inspect manually"))
				}
				checked++
				if changed {
					updated++
				}
				if err != nil {
					failed++
				}
				u.report(name, image, err)
				if !u.ready {
					break
				}
			}
		}
		u.summary(checked, updated, failed)
		switch {
		case u.stopping:
			return 0
		case u.Once && failed > 0:
			return 1
		case u.Once:
			return 0
		}
		select {
		case <-term:
			return 0
		case <-hup:
			clear(u.blocked)
			clear(u.unconfirmed)
		case <-time.After(u.Interval):
		}
	}
}

// received reports whether a signal is waiting on c, without blocking.
func received(c <-chan os.Signal) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (u *Updater) summary(checked, updated, failed int) {
	u.log.Info("cycle", "checked", checked, "updated", updated, "failed", failed, "next", time.Now().Add(u.Interval))
}

// report logs err, or that the previous error of name went away.
func (u *Updater) report(name, image string, err error) {
	switch {
	case err != nil:
		u.failing[name] = true
		u.log.Error("error", "container", name, "image", image, "error", err)
	case u.failing[name]:
		delete(u.failing, name)
		u.log.Info("error cleared", "container", name)
	}
}

// note logs a passive state once, when the container enters it.
func (u *Updater) note(name, state, image string) {
	if u.noted[name] != state {
		u.noted[name] = state
		u.log.Info(state, "container", name, "image", image)
	}
}

// prepare runs the startup checks, and completes a self-update when this
// process is the successor of one.
func (u *Updater) prepare(ctx context.Context) error {
	if err := u.findSelf(); err != nil {
		return err
	}
	if err := u.docker.Check(ctx); err != nil {
		return err
	}
	if err := u.rejectHelpers(ctx); err != nil {
		return err
	}
	return u.completeSelfUpdate(ctx)
}

// findSelf sets SelfID when picket runs in a container. A container whose ID
// cannot be found is an error: picket could otherwise stop itself while
// updating its own container.
func (u *Updater) findSelf() error {
	if u.SelfID != "" {
		return nil
	}
	if f, err := os.Open(mountinfoPath); err == nil {
		id, err := ContainerID(f)
		f.Close()
		if err != nil {
			return err
		}
		u.SelfID = id
	}
	if _, err := os.Stat(dockerenvPath); err == nil && u.SelfID == "" {
		return errors.New("cannot identify own Docker container")
	}
	return nil
}

var mountID = regexp.MustCompile(`/containers/([a-f0-9]{64})/`)

// Where findSelf reads its own mounts, and the file that marks a Docker
// container.
var mountinfoPath, dockerenvPath = "/proc/self/mountinfo", "/.dockerenv"

// ContainerID returns the ID of the container whose mountinfo r is, read from
// the source of the files Docker bind-mounts into every container. The path
// prefix varies (userns-remap adds one), so only its tail is matched. It
// returns "" outside a Docker container.
func ContainerID(r io.Reader) (string, error) {
	const limit = 4 << 20
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(b) > limit {
		return "", errors.New("cannot read mountinfo")
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		// Fields: mount ID, parent ID, major:minor, root, mount point, ...
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		switch f[4] {
		case "/etc/hostname", "/etc/resolv.conf", "/etc/hosts":
			if m := mountID.FindStringSubmatch(f[3]); m != nil {
				return m[1], nil
			}
		}
	}
	return "", nil
}

// rejectHelpers fails if a watched registry delegates its credentials to a
// helper program, before any container is touched.
func (u *Updater) rejectHelpers(ctx context.Context) error {
	for _, name := range u.Names {
		c, err := u.docker.Inspect(ctx, name)
		if err != nil {
			continue // reported by the cycle
		}
		ref, err := registry.Parse(c.Config.Image)
		if err != nil || ref.Digest != "" || localImageID(c.Config.Image, c.Image) {
			continue
		}
		if _, err := credentials.Lookup(u.CredentialsFile, ref.Host); errors.Is(err, credentials.ErrHelper) {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// completeSelfUpdate removes the predecessor when this process is the
// successor of a self-update (see takeover).
func (u *Updater) completeSelfUpdate(ctx context.Context) error {
	if u.SelfID == "" {
		return nil
	}
	self, err := u.docker.Inspect(ctx, u.SelfID)
	if err != nil {
		return err
	}
	if self.ID != u.SelfID {
		return errors.New("inspect returned another container for self")
	}
	for _, name := range u.Names {
		if self.Name == "/"+name+recoverySuffix {
			u.log.Warn("leftover", "container", name+recoverySuffix, "action", "inspect manually")
			return errors.New("predecessor restarted under its recovery name")
		}
		if self.Name != "/"+name {
			continue
		}
		predecessor, err := u.docker.Leftover(ctx, name+recoverySuffix)
		if err != nil || predecessor == "" || u.DryRun {
			return err
		}
		return u.takeover(ctx, name, self, predecessor)
	}
	return nil
}

// errLateStop reports a container that stopped after a stop whose reply was
// lost: picket cannot tell whether that was its own stop.
var errLateStop = errors.New("container stopped after an unconfirmed stop; inspect manually")

// localImageID reports whether ref names the container's image by its ID or a
// prefix of it, as "docker run 30ecbe150909" records it: such a container is
// pinned to a local image, with no tag to follow, although ref would also
// parse as a Docker Hub repository name.
func localImageID(ref, imageID string) bool {
	id := strings.TrimPrefix(ref, "sha256:")
	if id == "" || strings.Trim(id, "0123456789abcdef") != "" {
		return false
	}
	return strings.HasPrefix(strings.TrimPrefix(imageID, "sha256:"), id)
}

// check brings one container up to date. It returns the container's image
// reference, for the log, and whether the container was replaced.
func (u *Updater) check(ctx context.Context, name string) (string, bool, error) {
	if err := u.finishCleanup(ctx, name); err != nil {
		return "", false, err
	}
	if err := u.refuseLeftover(ctx, name); err != nil {
		return "", false, err
	}
	c, err := u.docker.Inspect(ctx, name)
	if err != nil {
		return "", false, err
	}
	if c.Name != "/"+name {
		// The daemon also resolves ID prefixes: only an exact name is watched.
		return "", false, errors.New("no container has exactly this name")
	}
	image := c.Config.Image
	ref, err := registry.Parse(image)
	if err != nil {
		return "", false, err
	}
	if run, ok := u.unconfirmed[name]; ok {
		switch {
		case run != runOf(c):
			delete(u.unconfirmed, name)
		case !c.State.Running:
			return image, false, errLateStop
		}
	}
	switch {
	case ref.Digest != "", localImageID(image, c.Image):
		u.note(name, "pinned", image)
		return image, false, nil
	case !c.State.Running:
		u.note(name, "stopped", image)
		if b, ok := u.blocked[name]; ok {
			// A failed rollback can leave it stopped: keep saying so.
			u.logBlock(name, image, b)
			return image, false, b.err
		}
		return image, false, nil
	case !c.Active():
		return image, false, errors.New("watched container is paused or restarting")
	}
	delete(u.noted, name)

	old, err := u.docker.ContainerImage(ctx, c)
	if err != nil {
		return image, false, err
	}
	login, err := credentials.Lookup(u.CredentialsFile, ref.Host)
	if err != nil {
		return image, false, err
	}
	remote, err := u.registry.Resolve(ctx, ref, login)
	if err != nil {
		return image, false, err
	}
	if registry.ContainsDigest(old.RepoDigests, remote.Digest) {
		delete(u.blocked, name)
		return image, false, nil
	}
	if err := u.checkBlocked(name, image, remote.Digest); err != nil {
		return image, false, err
	}
	from := ref.LocalDigest(old.RepoDigests)
	u.log.Info("update available", "container", name, "image", image, "from", from, "to", remote.Digest)
	if u.DryRun {
		return image, false, nil
	}

	platform := old.PlatformName()
	if platform == "" {
		return image, false, errors.New("cannot determine the running image's platform")
	}
	to, err := u.docker.Pull(ctx, ref.Repository(), ref.Tag, platform, remote.PullAuth(ref.Host))
	if err != nil {
		return image, false, err
	}
	var selection *recreate.Platform
	if c.ImageManifestDescriptor != nil {
		selection = &old.Platform
	}
	fresh, err := u.docker.Image(ctx, image, selection)
	if err != nil {
		return image, false, err
	}
	if !registry.ContainsDigest(fresh.RepoDigests, to) {
		return image, false, errors.New("tag no longer identifies the pulled manifest")
	}
	if fresh.Platform != old.Platform {
		return image, false, errors.New("tag does not identify the pulled platform")
	}
	if fresh.ManifestID() == old.ManifestID() {
		// The tag now names another manifest of the same image, as when a
		// multi-platform index changes for another platform only.
		delete(u.blocked, name)
		return image, false, nil
	}
	if err := u.checkBlocked(name, image, to); err != nil {
		return image, false, err
	}
	// The successor has no copy of the pull stream. It must be able to
	// identify the same digest from its own image before removing us.
	if c.ID == u.SelfID && ref.LocalDigest(fresh.RepoDigests) != to {
		return image, false, errors.New("cannot identify a unique successor digest")
	}
	delete(u.blocked, name)
	changed, err := u.replace(ctx, name, c, old, fresh, from, to)
	return image, changed, err
}

// finishCleanup retries the deletions left over by an earlier replacement.
func (u *Updater) finishCleanup(ctx context.Context, name string) error {
	p, ok := u.pending[name]
	if !ok {
		return nil
	}
	if err := u.clean(ctx, name, &p); err != nil {
		if errors.Is(err, errReplacementChanged) {
			// Leave the recovery copy to the operator. Once it is removed,
			// the ordinary leftover check lets updates resume.
			delete(u.pending, name)
		} else {
			u.pending[name] = p
		}
		return err
	}
	delete(u.pending, name)
	return nil
}

// refuseLeftover fails while a recovery copy of name exists: an interrupted
// replacement that only the operator can settle.
func (u *Updater) refuseLeftover(ctx context.Context, name string) error {
	id, err := u.docker.Leftover(ctx, name+recoverySuffix)
	if err != nil || id == "" {
		return err
	}
	u.log.Warn("leftover", "container", name+recoverySuffix, "action", "inspect manually")
	if b, ok := u.blocked[name]; ok {
		u.logBlock(name, "", b)
	}
	return errors.New("recovery container requires operator attention")
}

// checkBlocked fails, and says so, when digest is the one blocked for name.
func (u *Updater) checkBlocked(name, image, digest string) error {
	b, ok := u.blocked[name]
	if !ok || b.digest != digest {
		return nil
	}
	u.logBlock(name, image, b)
	return b.err
}

func (u *Updater) logBlock(name, image string, b block) {
	u.log.Warn("blocked", "container", name, "image", image, "to", b.digest, "since", b.since, "error", b.err)
}
