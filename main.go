// Command picket keeps the Docker containers named by the operator on the
// newest image behind their tag. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bpineau/picket/internal/credentials"
	"github.com/bpineau/picket/internal/dockerapi"
	"github.com/bpineau/picket/internal/registry"
	"github.com/bpineau/picket/internal/roots"
	"github.com/bpineau/picket/internal/updater"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

var containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type options struct {
	containers      []string
	socket          string // path of the Docker Unix socket
	credentialsFile string
	realms          string // extra registry=realm pairs allowed to receive credentials
	interval        time.Duration
	healthTimeout   time.Duration
	settle          time.Duration
	once            bool
	dryRun          bool
}

// parse reads the flags in args and, for each flag not given there, the
// PICKET_* environment variable of the same name.
func parse(args []string, getenv func(string) (string, bool), out io.Writer) (options, error) {
	var o options
	var containers, dockerHost string
	f := flag.NewFlagSet("picket", flag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&containers, "containers", "", "comma-separated container names (required)")
	f.DurationVar(&o.interval, "interval", 5*time.Minute, "time between cycles")
	f.StringVar(&dockerHost, "docker-host", "unix:///var/run/docker.sock", "Docker Unix socket URL")
	f.StringVar(&o.credentialsFile, "docker-config", "", "Docker config.json path")
	f.StringVar(&o.realms, "auth-realm-host", "", "comma-separated registry=realm host pairs")
	f.DurationVar(&o.healthTimeout, "health-timeout", 2*time.Minute, "maximum wait for healthy state")
	f.DurationVar(&o.settle, "settle", 10*time.Second, "observation time without a healthcheck")
	f.BoolVar(&o.once, "once", false, "exit after one cycle")
	f.BoolVar(&o.dryRun, "dry-run", false, "report available updates without making changes")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	if err := fromEnvironment(f, getenv); err != nil {
		return o, err
	}

	u, err := url.Parse(dockerHost)
	if err != nil || u.Scheme != "unix" || u.Host != "" || u.User != nil ||
		!strings.HasPrefix(u.Path, "/") || u.RawQuery != "" || u.Fragment != "" {
		return o, errors.New("docker-host requires an absolute Unix socket URL")
	}
	o.socket = u.Path
	if o.interval <= 0 || o.healthTimeout <= 0 || o.settle <= 0 {
		return o, errors.New("durations must be positive")
	}
	for name := range strings.SplitSeq(containers, ",") {
		switch {
		case !containerName.MatchString(name):
			return o, fmt.Errorf("invalid container name %q", name)
		case strings.HasSuffix(name, "-picket-old"):
			return o, fmt.Errorf("container name %q uses the reserved suffix -picket-old", name)
		case slices.Contains(o.containers, name):
			return o, fmt.Errorf("container %q is listed twice", name)
		}
		o.containers = append(o.containers, name)
	}
	return o, nil
}

// fromEnvironment sets every flag not given on the command line from its
// PICKET_* variable: --health-timeout reads PICKET_HEALTH_TIMEOUT.
func fromEnvironment(f *flag.FlagSet, getenv func(string) (string, bool)) error {
	given := map[string]bool{}
	f.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	var err error
	f.VisitAll(func(fl *flag.Flag) {
		key := "PICKET_" + strings.ToUpper(strings.ReplaceAll(fl.Name, "-", "_"))
		value, ok := getenv(key)
		if given[fl.Name] || !ok || err != nil {
			return
		}
		if f.Set(fl.Name, value) != nil {
			err = fmt.Errorf("invalid %s", key)
		}
	})
	return err
}

func main() { os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)) }

// run is picket from its arguments to its exit status: 0 after a clean stop,
// 1 when a --once cycle failed, 2 for a configuration error. The log goes to
// stdout, flag usage to stderr.
func run(args []string, getenv func(string) (string, bool), stdout, stderr io.Writer) int {
	log := slog.New(slog.NewTextHandler(stdout, nil))
	fail := func(err error) int {
		log.Error("error", "container", "", "image", "", "error", err)
		return 2
	}
	o, err := parse(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return fail(err)
	}
	realms, err := credentials.ParseRealms(o.realms)
	if err != nil {
		return fail(err)
	}
	if err := credentials.Validate(o.credentialsFile); err != nil {
		return fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	log.Info("start", "version", version, "containers", strings.Join(o.containers, ","),
		"interval", o.interval, "api_version", dockerapi.Version)
	u := updater.New(updater.Options{
		Names:           o.containers,
		CredentialsFile: o.credentialsFile,
		Interval:        o.interval,
		HealthTimeout:   o.healthTimeout,
		Settle:          o.settle,
		Once:            o.once,
		DryRun:          o.dryRun,
	}, dockerapi.New(o.socket), registry.New(roots.Pool(), realms), log)
	return u.Run(ctx, hup)
}
