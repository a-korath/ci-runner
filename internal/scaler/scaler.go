// Package scaler starts runners when GitHub has jobs for them and records what
// happens to each one. It is the only package that moves a runner forward
// through the state machine in docs/adr/0001-job-state-machine.md.
package scaler

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/a-korath/ci-runner/internal/executor"
	"github.com/a-korath/ci-runner/internal/store"
	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// GitHub manages runner registrations.
type GitHub interface {
	// Register creates a single-use runner and returns its ID and JIT config.
	Register(ctx context.Context, name string) (id int64, jitConfig string, err error)
	// Unregister deletes a runner. An id of 0 means unknown, so it is looked up
	// by name. A runner that doesn't exist is not an error.
	Unregister(ctx context.Context, name string, id int64) error
}

// Runtime runs runners. *executor.Executor implements it.
type Runtime interface {
	Start(ctx context.Context, name, jitConfig string) error
	Remove(ctx context.Context, name string) error
	// Finish removes a container whose job is over, letting it exit first.
	Finish(ctx context.Context, name string) error
	List(ctx context.Context) ([]executor.Container, error)
}

type Config struct {
	Store   *store.Store
	GitHub  GitHub
	Runtime Runtime
	// Acquire claims jobs GitHub has offered: MessageSessionClient.AcquireJobs.
	Acquire    func(ctx context.Context, requestIDs []int64) ([]int64, error)
	Repos      []string // "owner/name"; jobs from any other repo are not claimed
	MaxRunners int
	Log        *slog.Logger
}

// Scaler implements listener.Scaler. Errors it returns are fatal: ci-runnerd
// exits, the message is not acknowledged, and Recover runs after the restart.
type Scaler struct {
	Config
	assigned int // jobs GitHub last said it had assigned to us
}

var (
	_ listener.Scaler = (*Scaler)(nil)
	_ Runtime         = (*executor.Executor)(nil)
)

func New(c Config) *Scaler { return &Scaler{Config: c} }

// Recover settles runners that were still starting when ci-runnerd last
// stopped. Call it once, before the first Scale.
func (s *Scaler) Recover(ctx context.Context) error {
	runners, err := s.Store.Live(ctx)
	if err != nil {
		return err
	}
	list, err := s.Runtime.List(ctx)
	if err != nil {
		return err
	}
	states := make(map[string]executor.State)
	for _, c := range list {
		states[c.Name] = c.State
	}
	for _, r := range runners {
		if r.State != store.Pending {
			continue
		}
		switch states[r.Name] {
		case executor.Running, executor.Exited:
			// It may already have been given a job, so keep it. If it has
			// exited, the reconciler's grace period decides what happens.
			s.Log.Info("recovered runner", "runner", r.Name)
			if _, err := s.Store.MarkIdle(ctx, r.Name); err != nil {
				return err
			}
		default: // never started, or no container
			s.Log.Warn("runner never started", "runner", r.Name)
			if err := s.failStart(ctx, r.Name, r.GitHubRunnerID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Scale handles one message. GitHub can deliver the same message again, so
// every step is safe to repeat. A nil message means nothing new happened.
func (s *Scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	var finished []string
	if msg != nil {
		if err := s.acquire(ctx, msg.JobAvailableMessages); err != nil {
			return err
		}
		for _, m := range msg.JobStartedMessages {
			if err := s.markBusy(ctx, m.RunnerName, m.JobMessageBase); err != nil {
				return err
			}
		}
		for _, m := range msg.JobCompletedMessages {
			if m.RunnerName == "" {
				continue // canceled before it reached a runner
			}
			if err := s.complete(ctx, m); err != nil {
				return err
			}
			finished = append(finished, m.RunnerName)
		}
		if msg.Statistics != nil {
			s.assigned = msg.Statistics.TotalAssignedJobs
		}
	}
	// Do this for nil messages too, to replace runners that have failed.
	if err := s.scaleUp(ctx); err != nil {
		return err
	}
	// Last, so that waiting for old runners to exit doesn't delay new ones.
	// This runs even if the row was already final, because an earlier attempt
	// may have stopped before getting here.
	for _, name := range finished {
		if err := s.Runtime.Finish(ctx, name); err != nil {
			s.Log.Error("could not remove container", "runner", name, "err", err)
		}
	}
	return nil
}

func (s *Scaler) acquire(ctx context.Context, jobs []*scaleset.JobAvailable) error {
	var ids []int64
	for _, j := range jobs {
		repo := j.OwnerName + "/" + j.RepositoryName
		if !slices.ContainsFunc(s.Repos, func(r string) bool { return strings.EqualFold(r, repo) }) {
			s.Log.Warn("ignoring job from a repo that is not allowed", "repo", repo, "job", j.JobID)
			continue
		}
		ids = append(ids, j.RunnerRequestID)
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := s.Acquire(ctx, ids); err != nil {
		return fmt.Errorf("acquire jobs: %w", err)
	}
	return nil
}

func (s *Scaler) markBusy(ctx context.Context, name string, job scaleset.JobMessageBase) error {
	changed, err := s.Store.MarkBusy(ctx, name, store.Job{
		ID:       job.JobID,
		Repo:     job.OwnerName + "/" + job.RepositoryName,
		Workflow: job.JobWorkflowRef,
	}, job.RunnerAssignTime)
	if changed {
		s.Log.Info("runner busy", "runner", name, "job", job.JobID)
	}
	return err
}

func (s *Scaler) complete(ctx context.Context, m *scaleset.JobCompleted) error {
	// Normally a no-op, but it records the job if JobStarted never arrived.
	if err := s.markBusy(ctx, m.RunnerName, m.JobMessageBase); err != nil {
		return err
	}
	changed, err := s.Store.MarkDone(ctx, m.RunnerName, m.FinishTime)
	if err != nil {
		return err
	}
	if changed {
		s.Log.Info("runner done", "runner", m.RunnerName, "job", m.JobID, "result", m.Result)
	}
	return nil
}

// scaleUp starts runners until there is one per assigned job, up to
// MaxRunners. It never stops surplus idle runners.
func (s *Scaler) scaleUp(ctx context.Context) error {
	live, err := s.Store.Live(ctx)
	if err != nil {
		return err
	}
	// ponytail: starts one at a time. Start them in parallel if a burst makes
	// this a visible part of queue wait.
	for range min(s.assigned, s.MaxRunners) - len(live) {
		started, err := s.start(ctx)
		if err != nil {
			return err
		}
		if !started {
			return nil // GitHub or Docker is failing; try again on the next poll
		}
	}
	return nil
}

// start reports whether a runner started. Only database errors and shutdown
// are returned as errors.
func (s *Scaler) start(ctx context.Context) (bool, error) {
	name := "cir-" + strings.ToLower(rand.Text())
	if err := s.Store.Insert(ctx, name); err != nil {
		return false, err
	}
	id, jitConfig, err := s.GitHub.Register(ctx, name)
	if err == nil {
		if err := s.Store.SetGitHubRunnerID(ctx, name, id); err != nil {
			return false, err
		}
		err = s.Runtime.Start(ctx, name, jitConfig)
	}
	if ctx.Err() != nil {
		return false, ctx.Err() // leave the row for Recover
	}
	if err != nil {
		s.Log.Error("could not start runner", "runner", name, "err", err)
		return false, s.failStart(ctx, name, id)
	}
	idle, err := s.Store.MarkIdle(ctx, name)
	if err != nil {
		return false, err
	}
	if !idle {
		// It took so long that the reconciler gave up on it.
		s.Log.Warn("runner started too late", "runner", name)
		s.cleanUp(ctx, name, id)
		return false, nil
	}
	s.Log.Info("runner idle", "runner", name)
	return true, nil
}

func (s *Scaler) failStart(ctx context.Context, name string, id int64) error {
	if _, err := s.Store.MarkFailed(ctx, name, store.Pending, store.ReasonStartError); err != nil {
		return err
	}
	s.cleanUp(ctx, name, id)
	return nil
}

func (s *Scaler) cleanUp(ctx context.Context, name string, id int64) {
	s.remove(ctx, name)
	if err := s.GitHub.Unregister(ctx, name, id); err != nil {
		s.Log.Error("could not unregister runner", "runner", name, "err", err)
	}
}

// remove only logs failures, because the reconciler retries them.
func (s *Scaler) remove(ctx context.Context, name string) {
	if err := s.Runtime.Remove(ctx, name); err != nil {
		s.Log.Error("could not remove container", "runner", name, "err", err)
	}
}
