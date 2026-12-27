// Package reconciler compares what should be running with what is, and cleans
// up the difference. It only ever marks runners failed or removes containers;
// moving runners forward is the scaler's job. The rules are in
// docs/adr/0001-job-state-machine.md.
package reconciler

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/a-korath/ci-runner/internal/executor"
	"github.com/a-korath/ci-runner/internal/store"
)

const (
	interval     = 60 * time.Second
	pendingLimit = 60 * time.Second
	jobLimit     = 60 * time.Minute

	// exitGrace is how long JobCompleted may take to arrive after a container
	// exits. It is a guess until v0.1 measures the real delay.
	exitGrace = 30 * time.Second
)

type GitHub interface {
	Unregister(ctx context.Context, name string, id int64) error
}

type Runtime interface {
	Remove(ctx context.Context, name string) error
	List(ctx context.Context) ([]executor.Container, error)
}

type Reconciler struct {
	store     *store.Store
	github    GitHub
	runtime   Runtime
	log       *slog.Logger
	now       func() time.Time
	connected atomic.Pointer[time.Time]
}

func New(s *store.Store, g GitHub, r Runtime, log *slog.Logger) *Reconciler {
	return &Reconciler{store: s, github: g, runtime: r, log: log, now: time.Now}
}

// Connected records that the GitHub message session is open. Until then no
// runner is failed because its container exited, since a JobCompleted for it
// may be waiting.
func (r *Reconciler) Connected() {
	t := r.now()
	r.connected.Store(&t)
}

// Run reconciles now and then once per interval, until ctx is done or the
// database fails.
func (r *Reconciler) Run(ctx context.Context) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := r.tick(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// tick makes one pass. It returns only database errors; Docker and GitHub
// errors are logged and retried on the next pass.
//
// The scaler keeps working during a pass, so rows are read both before and
// after the containers are listed. A row read before the list whose container
// is missing has really lost it, and a container with no live row after the
// list is really a leftover. Any one order would get one of those wrong.
func (r *Reconciler) tick(ctx context.Context) error {
	before, err := r.store.Live(ctx)
	if err != nil {
		return err
	}
	list, err := r.runtime.List(ctx)
	if err != nil {
		r.log.Error("could not list containers", "err", err)
		return ctx.Err()
	}
	containers := make(map[string]executor.Container)
	for _, c := range list {
		containers[c.Name] = c
	}

	for _, runner := range before {
		c, exists := containers[runner.Name]
		reason := r.failure(runner, c, exists)
		if reason == "" {
			continue
		}
		failed, err := r.store.MarkFailed(ctx, runner.Name, runner.State, reason)
		if err != nil {
			return err
		}
		if !failed {
			continue // the scaler moved it on first
		}
		r.log.Warn("runner failed", "runner", runner.Name, "was", runner.State, "reason", reason, "job", runner.Job.ID)
		// Stop the job first: GitHub won't unregister a runner that is working.
		if exists {
			r.remove(ctx, runner.Name)
			delete(containers, runner.Name)
		}
		if err := r.github.Unregister(ctx, runner.Name, runner.GitHubRunnerID); err != nil {
			r.log.Error("could not unregister runner", "runner", runner.Name, "err", err)
		}
	}

	after, err := r.store.Live(ctx)
	if err != nil {
		return err
	}
	for _, runner := range after {
		delete(containers, runner.Name)
	}
	for name := range containers {
		r.log.Warn("removing leftover container", "runner", name)
		r.remove(ctx, name)
	}
	return nil
}

// failure returns why the runner has failed, or "" if it hasn't.
func (r *Reconciler) failure(runner store.Runner, c executor.Container, exists bool) store.Reason {
	now := r.now()
	switch {
	case runner.State == store.Pending:
		if !exists && now.Sub(runner.CreatedAt) > pendingLimit {
			return store.ReasonStartError
		}
	case !exists:
		return store.ReasonOrphaned
	case c.State == executor.Exited:
		if !r.graceOver(now, c.ExitedAt) {
			return ""
		}
		if runner.State == store.Idle {
			return store.ReasonExitedWithoutJob
		}
		return store.ReasonOrphaned
	case runner.State == store.Busy && now.Sub(runner.StartedAt) > jobLimit:
		return store.ReasonTimeout
	}
	return ""
}

func (r *Reconciler) graceOver(now, exitedAt time.Time) bool {
	connected := r.connected.Load()
	return connected != nil && now.Sub(exitedAt) > exitGrace && now.Sub(*connected) > exitGrace
}

func (r *Reconciler) remove(ctx context.Context, name string) {
	if err := r.runtime.Remove(ctx, name); err != nil {
		r.log.Error("could not remove container", "runner", name, "err", err)
	}
}
