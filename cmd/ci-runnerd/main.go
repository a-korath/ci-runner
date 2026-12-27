// Command ci-runnerd runs GitHub Actions jobs for one repo in throwaway
// containers on this machine. See docs/adr/0001-job-state-machine.md.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/a-korath/ci-runner/internal/executor"
	"github.com/a-korath/ci-runner/internal/reconciler"
	"github.com/a-korath/ci-runner/internal/scaler"
	"github.com/a-korath/ci-runner/internal/store"
	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

const (
	scaleSetName       = "ci-runner" // what workflows put in runs-on
	defaultGroupID     = 1
	sessionRetryDelay  = 10 * time.Second
	sessionCloseWindow = 10 * time.Second
)

type config struct {
	repo           string
	clientID       string
	installationID int64
	keyPath        string
	dbPath         string
	image          string
	maxRunners     int
}

func parseFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("ci-runnerd", flag.ContinueOnError)
	fs.StringVar(&c.repo, "repo", "", "repo to run jobs for, as owner/name")
	fs.StringVar(&c.clientID, "client-id", "", "GitHub App client ID")
	fs.Int64Var(&c.installationID, "installation-id", 0, "GitHub App installation ID")
	fs.StringVar(&c.keyPath, "key", "", "path to the GitHub App private key")
	fs.StringVar(&c.dbPath, "db", "ci-runner.db", "path to the SQLite database")
	fs.StringVar(&c.image, "image", executor.DefaultImage, "runner image, pinned by digest or local image ID")
	fs.IntVar(&c.maxRunners, "max-runners", 2, "most runners to have at once")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	owner, name, ok := strings.Cut(c.repo, "/")
	switch {
	case !ok || owner == "" || name == "" || strings.Contains(name, "/"):
		return c, errors.New("-repo must be owner/name")
	case c.clientID == "" || c.installationID <= 0 || c.keyPath == "":
		return c, errors.New("-client-id, -installation-id and -key are required")
	case c.maxRunners < 1:
		return c, errors.New("-max-runners must be at least 1")
	}
	return c, nil
}

// readKey refuses a key that other users on this machine could read.
func readKey(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("read private key: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("private key %s is readable by other users; run chmod 600 on it", path)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read private key: %w", err)
	}
	return string(key), nil
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	c, err := parseFlags(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = run(ctx, c, log)
		if ctx.Err() != nil {
			log.Info("stopped; running jobs continue in Docker", "err", err)
			return
		}
	}
	log.Error("ci-runnerd failed", "err", err)
	os.Exit(1)
}

// run works until ctx is done or something fails. It leaves containers
// running, because the next start picks them up again.
func run(ctx context.Context, c config, log *slog.Logger) error {
	key, err := readKey(c.keyPath)
	if err != nil {
		return err
	}
	db, err := store.Open(ctx, c.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	docker, err := executor.New(c.image)
	if err != nil {
		return err
	}
	defer docker.Close()
	log.Info("preparing Docker; the first image download can take a few minutes")
	if err := docker.Prepare(ctx); err != nil {
		return err
	}

	info := scaleset.SystemInfo{System: "ci-runner", Subsystem: "ci-runnerd"}
	client, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
		GitHubConfigURL: "https://github.com/" + c.repo,
		GitHubAppAuth:   scaleset.GitHubAppAuth{ClientID: c.clientID, InstallationID: c.installationID, PrivateKey: key},
		SystemInfo:      info,
	})
	if err != nil {
		return fmt.Errorf("create GitHub client: %w", err)
	}
	set, err := ensureScaleSet(ctx, client)
	if err != nil {
		return err
	}
	info.ScaleSetID = set.ID
	client.SetSystemInfo(info)
	log.Info("scale set ready", "id", set.ID, "runs-on", scaleSetName, "repo", c.repo)

	github := scaler.ScaleSet{Client: client, ID: set.ID}
	var session *scaleset.MessageSessionClient // set before the first Scale
	scale := scaler.New(scaler.Config{
		Store: db, GitHub: github, Runtime: docker,
		Acquire: func(ctx context.Context, ids []int64) ([]int64, error) {
			return session.AcquireJobs(ctx, ids)
		},
		Repos: []string{c.repo}, MaxRunners: c.maxRunners, Log: log,
	})
	if err := scale.Recover(ctx); err != nil {
		return fmt.Errorf("recover: %w", err)
	}

	// Either side failing stops the other. Wait for both before closing the
	// database.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	rec := reconciler.New(db, github, docker, log)
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		cancel(fmt.Errorf("reconciler: %w", rec.Run(ctx)))
	}()
	defer func() { <-recDone }()
	defer cancel(nil) // runs before the wait above

	session, err = openSession(ctx, client, set.ID, log)
	if err != nil {
		return cmp.Or(context.Cause(ctx), err)
	}
	defer func() {
		// Otherwise GitHub refuses the next session until this one expires.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCloseWindow)
		defer cancel()
		if err := session.Close(ctx); err != nil {
			log.Warn("could not close GitHub session", "err", err)
		}
	}()
	rec.Connected()
	log.Info("waiting for jobs", "max-runners", c.maxRunners)

	l, err := listener.New(session, listener.Config{ScaleSetID: set.ID, MaxRunners: c.maxRunners})
	if err != nil {
		return err
	}
	err = l.Run(ctx, scale)
	return cmp.Or(context.Cause(ctx), err)
}

func ensureScaleSet(ctx context.Context, client *scaleset.Client) (*scaleset.RunnerScaleSet, error) {
	set, err := client.GetRunnerScaleSet(ctx, defaultGroupID, scaleSetName)
	if err != nil {
		return nil, fmt.Errorf("find scale set: %w", err)
	}
	if set != nil {
		return set, nil
	}
	set, err = client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name:          scaleSetName,
		RunnerGroupID: defaultGroupID,
		Labels:        []scaleset.Label{{Type: "System", Name: scaleSetName}},
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}, // the image is pinned
	})
	if err != nil {
		return nil, fmt.Errorf("create scale set: %w", err)
	}
	return set, nil
}

// openSession waits while GitHub still holds the session of a ci-runnerd that
// was killed.
func openSession(ctx context.Context, client *scaleset.Client, setID int, log *slog.Logger) (*scaleset.MessageSessionClient, error) {
	owner, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	for {
		session, err := client.MessageSessionClient(ctx, setID, owner)
		if !errors.Is(err, scaleset.ConflictError) {
			return session, err
		}
		log.Warn("another session is open; waiting for it to expire", "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sessionRetryDelay):
		}
	}
}
