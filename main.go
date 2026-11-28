// Command picket updates the Docker containers named by the operator.
package main

import (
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

var version = "dev"
var containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type options struct {
	names                    []string
	socket, config, realms   string
	interval, health, settle time.Duration
	once, dry                bool
}

func parse(args []string, getenv func(string) (string, bool), out io.Writer) (options, error) {
	var o options
	var names, host string
	f := flag.NewFlagSet("picket", flag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&names, "containers", "", "comma-separated container names (required)")
	f.DurationVar(&o.interval, "interval", 5*time.Minute, "time between cycles")
	f.StringVar(&host, "docker-host", "unix:///var/run/docker.sock", "Docker Unix socket URL")
	f.StringVar(&o.config, "docker-config", "", "Docker config.json path")
	f.StringVar(&o.realms, "auth-realm-host", "", "comma-separated registry=realm host pairs")
	f.DurationVar(&o.health, "health-timeout", 2*time.Minute, "maximum wait for healthy state")
	f.DurationVar(&o.settle, "settle", 10*time.Second, "observation time without a healthcheck")
	f.BoolVar(&o.once, "once", false, "exit after one cycle")
	f.BoolVar(&o.dry, "dry-run", false, "report available updates without making changes")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	var envErr error
	explicit := map[string]bool{}
	f.Visit(func(v *flag.Flag) { explicit[v.Name] = true })
	f.VisitAll(func(v *flag.Flag) {
		if explicit[v.Name] {
			return
		}
		key := "PICKET_" + strings.ToUpper(strings.ReplaceAll(v.Name, "-", "_"))
		if s, ok := getenv(key); ok {
			if err := f.Set(v.Name, s); err != nil {
				envErr = fmt.Errorf("invalid %s", key)
			}
		}
	})
	if envErr != nil {
		return o, envErr
	}
	if f.NArg() != 0 {
		return o, errors.New("unexpected positional arguments")
	}
	u, err := url.Parse(host)
	if err != nil || u.Scheme != "unix" || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") || u.RawQuery != "" || u.Fragment != "" {
		return o, errors.New("docker-host requires an absolute Unix socket URL")
	}
	o.socket = u.Path
	if o.interval <= 0 || o.health <= 0 || o.settle <= 0 {
		return o, errors.New("durations must be positive")
	}
	for name := range strings.SplitSeq(names, ",") {
		if !containerName.MatchString(name) || strings.HasSuffix(name, "-picket-old") || slices.Contains(o.names, name) {
			return o, errors.New("invalid, reserved or duplicate container name")
		}
		o.names = append(o.names, name)
	}
	return o, nil
}

func main() { os.Exit(run()) }
func run() int {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	o, err := parse(os.Args[1:], os.LookupEnv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		log.Error("error", "container", "", "image", "", "error", err)
		return 2
	}
	realms, err := credentials.ParseRealms(o.realms)
	if err == nil {
		err = credentials.Validate(o.config)
	}
	if err != nil {
		log.Error("error", "container", "", "image", "", "error", err)
		return 2
	}
	term := make(chan os.Signal, 1)
	hup := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, os.Interrupt)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(term)
	defer signal.Stop(hup)
	log.Info("start", "version", version, "containers", strings.Join(o.names, ","), "interval", o.interval, "api_version", dockerapi.Version)
	u := updater.New(updater.Options{Names: o.names, Config: o.config, Interval: o.interval, HealthTimeout: o.health, Settle: o.settle, Once: o.once, DryRun: o.dry}, dockerapi.New(o.socket), registry.New(roots.Pool(), realms), log)
	return u.Run(term, hup)
}
