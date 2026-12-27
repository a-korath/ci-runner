package reconciler

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/a-korath/ci-runner/internal/executor"
	"github.com/a-korath/ci-runner/internal/store"
)

type fake struct {
	containers   map[string]executor.Container
	unregistered map[string]int64
	removeErr    error
	listErr      error
	beforeList   func() // the scaler acting between the row read and the list
	afterList    func()
}

func (f *fake) Unregister(_ context.Context, name string, id int64) error {
	f.unregistered[name] = id
	return nil
}

func (f *fake) Remove(_ context.Context, name string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	delete(f.containers, name)
	return nil
}

func (f *fake) List(context.Context) ([]executor.Container, error) {
	if f.beforeList != nil {
		f.beforeList()
	}
	var out []executor.Container
	for _, c := range f.containers {
		out = append(out, c)
	}
	if f.afterList != nil {
		f.afterList()
	}
	return out, f.listErr
}

type harness struct {
	*Reconciler
	*fake
	path  string
	clock time.Time
}

func newHarness(t *testing.T) *harness {
	h := &harness{
		fake:  &fake{containers: map[string]executor.Container{}, unregistered: map[string]int64{}},
		path:  filepath.Join(t.TempDir(), "test.db"),
		clock: time.Now(),
	}
	s, err := store.Open(t.Context(), h.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h.Reconciler = New(s, h.fake, h.fake, slog.New(slog.DiscardHandler))
	h.now = func() time.Time { return h.clock }
	return h
}

// add creates a runner in the given state, or no row if state is empty.
func (h *harness) add(t *testing.T, name string, state store.State) {
	t.Helper()
	ctx := t.Context()
	must := func(ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if state == "" {
		return
	}
	must(true, h.store.Insert(ctx, name))
	must(true, h.store.SetGitHubRunnerID(ctx, name, 7))
	switch state {
	case store.Idle:
		must(h.store.MarkIdle(ctx, name))
	case store.Busy, store.Done:
		must(h.store.MarkIdle(ctx, name))
		must(h.store.MarkBusy(ctx, name, store.Job{ID: "j"}, time.Time{}))
		if state == store.Done {
			must(h.store.MarkDone(ctx, name, time.Time{}))
		}
	case store.Failed:
		must(h.store.MarkFailed(ctx, name, store.Pending, store.ReasonStartError))
	}
}

func (h *harness) row(t *testing.T, name string) string {
	t.Helper()
	db, err := sql.Open("sqlite", h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state, reason string
	err = db.QueryRow(`SELECT state, reason FROM runners WHERE name=?`, name).Scan(&state, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	if reason != "" {
		return state + "/" + reason
	}
	return state
}

func (h *harness) pass(t *testing.T) {
	t.Helper()
	if err := h.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Each case is one line of the table in ADR 0001, or just inside its limit.
func TestRules(t *testing.T) {
	const missing = executor.State("missing")
	for _, c := range []struct {
		name      string
		row       store.State
		container executor.State
		age       time.Duration // since the row changed and the container exited
		want      string
		kept      bool // the container is still there afterwards
	}{
		{"pending, still starting", store.Pending, missing, 50 * time.Second, "pending", false},
		{"pending too long", store.Pending, missing, 70 * time.Second, "failed/start_error", false},
		{"pending, container created", store.Pending, executor.Created, 70 * time.Second, "pending", true},
		{"pending, container running", store.Pending, executor.Running, 70 * time.Second, "pending", true},
		{"idle for days", store.Idle, executor.Running, 72 * time.Hour, "idle", true},
		{"busy", store.Busy, executor.Running, 59 * time.Minute, "busy", true},
		{"busy too long", store.Busy, executor.Running, 61 * time.Minute, "failed/timeout", false},
		{"idle, container missing", store.Idle, missing, 0, "failed/orphaned", false},
		{"busy, container missing", store.Busy, missing, 0, "failed/orphaned", false},
		{"busy, just exited", store.Busy, executor.Exited, 25 * time.Second, "busy", true},
		{"busy, exited", store.Busy, executor.Exited, 35 * time.Second, "failed/orphaned", false},
		{"idle, just exited", store.Idle, executor.Exited, 25 * time.Second, "idle", true},
		{"idle, exited", store.Idle, executor.Exited, 35 * time.Second, "failed/exited_without_job", false},
		{"done, running", store.Done, executor.Running, 0, "done", false},
		{"done, exited", store.Done, executor.Exited, 0, "done", false},
		{"failed, created", store.Failed, executor.Created, 0, "failed/start_error", false},
		{"no row", "", executor.Running, 0, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.add(t, "r1", c.row)
			if c.container != missing {
				ctr := executor.Container{Name: "r1", State: c.container}
				if c.container == executor.Exited {
					ctr.ExitedAt = h.clock
				}
				h.containers["r1"] = ctr
			}
			h.Connected()
			h.clock = h.clock.Add(c.age)
			h.pass(t)

			if got := h.row(t, "r1"); got != c.want {
				t.Errorf("row is %q, want %q", got, c.want)
			}
			if _, kept := h.containers["r1"]; kept != c.kept {
				t.Errorf("container kept = %v, want %v", kept, c.kept)
			}
			live := c.row == store.Pending || c.row == store.Idle || c.row == store.Busy
			newlyFailed := live && c.want != string(c.row)
			if id, ok := h.unregistered["r1"]; ok != newlyFailed || (ok && id != 7) {
				t.Errorf("unregistered = %v (ID %d), want %v", ok, id, newlyFailed)
			}
		})
	}
}

// A job can finish while ci-runnerd is down, so the grace period starts at the
// later of the exit and the reconnection.
func TestGraceStartsAtReconnection(t *testing.T) {
	h := newHarness(t)
	h.add(t, "r1", store.Busy)
	h.containers["r1"] = executor.Container{Name: "r1", State: executor.Exited, ExitedAt: h.clock}
	for _, step := range []struct {
		wait    time.Duration
		connect bool
		want    string
	}{
		{5 * time.Minute, false, "busy"}, // not connected yet
		{0, true, "busy"},
		{25 * time.Second, false, "busy"},
		{10 * time.Second, false, "failed/orphaned"},
	} {
		h.clock = h.clock.Add(step.wait)
		if step.connect {
			h.Connected()
		}
		h.pass(t)
		if got := h.row(t, "r1"); got != step.want {
			t.Fatalf("after %+v: %s", step, got)
		}
	}
}

// The scaler starts a runner at either moment of a pass. It must survive.
func TestRunnerStartedDuringPassSurvives(t *testing.T) {
	for _, when := range []string{"before list", "after list"} {
		t.Run(when, func(t *testing.T) {
			h := newHarness(t)
			start := func() {
				h.add(t, "new", store.Idle)
				h.containers["new"] = executor.Container{Name: "new", State: executor.Running}
			}
			if when == "before list" {
				h.beforeList = start
			} else {
				h.afterList = start
			}
			h.pass(t)
			if _, ok := h.containers["new"]; !ok || h.row(t, "new") != "idle" {
				t.Fatalf("new runner was killed: %s, %v", h.row(t, "new"), h.containers)
			}
		})
	}
}

// The scaler finishes a job, removing the container, just before the list.
func TestJobCompletedDuringPassStaysDone(t *testing.T) {
	h := newHarness(t)
	h.add(t, "r1", store.Busy)
	h.containers["r1"] = executor.Container{Name: "r1", State: executor.Running}
	h.beforeList = func() {
		if _, err := h.store.MarkDone(t.Context(), "r1", time.Time{}); err != nil {
			t.Fatal(err)
		}
		delete(h.containers, "r1")
	}
	h.pass(t)
	if got := h.row(t, "r1"); got != "done" || len(h.unregistered) != 0 {
		t.Fatalf("got %s, unregistered %v", got, h.unregistered)
	}
}

func TestDockerErrorsAreRetried(t *testing.T) {
	h := newHarness(t)
	h.add(t, "r1", store.Busy)
	h.listErr = errors.New("docker is down")
	h.pass(t) // an empty list from a failed call must not look like missing containers
	if got := h.row(t, "r1"); got != "busy" {
		t.Fatalf("got %s, want busy", got)
	}

	h.listErr = nil
	h.containers["leak"] = executor.Container{Name: "leak", State: executor.Running}
	h.removeErr = errors.New("busy")
	h.pass(t)
	h.removeErr = nil
	h.pass(t)
	if _, ok := h.containers["leak"]; ok {
		t.Fatal("failed removal was not retried")
	}
}

func TestDatabaseErrorIsFatal(t *testing.T) {
	h := newHarness(t)
	h.store.Close()
	if err := h.Run(t.Context()); err == nil {
		t.Fatal("want error")
	}
}
