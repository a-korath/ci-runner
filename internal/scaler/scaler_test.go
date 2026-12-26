package scaler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/a-korath/ci-runner/internal/executor"
	"github.com/a-korath/ci-runner/internal/store"
	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"
)

// world is GitHub and Docker: everything that survives a ci-runnerd crash.
type world struct {
	registered map[string]int64
	containers map[string]executor.State
	acquired   []int64
	nextID     int64
	order      []string
	at         func(point string) error // called around each side effect
}

func (w *world) hit(point string) error {
	if w.at == nil {
		return nil
	}
	return w.at(point)
}

func (w *world) Register(_ context.Context, name string) (int64, string, error) {
	if err := w.hit("before register"); err != nil {
		return 0, "", err
	}
	w.nextID++
	w.registered[name] = w.nextID
	return w.nextID, "jit", w.hit("after register")
}

func (w *world) Unregister(_ context.Context, name string, id int64) error {
	if id != 0 && w.registered[name] != 0 && w.registered[name] != id {
		return fmt.Errorf("%s has ID %d, not %d", name, w.registered[name], id)
	}
	delete(w.registered, name)
	return nil
}

func (w *world) Start(_ context.Context, name, _ string) error {
	if err := w.hit("before create"); err != nil {
		return err
	}
	w.order = append(w.order, "start")
	w.containers[name] = executor.Created
	if err := w.hit("after create"); err != nil {
		return err
	}
	w.containers[name] = executor.Running
	return w.hit("after start")
}

func (w *world) Remove(_ context.Context, name string) error {
	if err := w.hit("before remove"); err != nil {
		return err
	}
	delete(w.containers, name)
	return nil
}

func (w *world) Finish(ctx context.Context, name string) error {
	w.order = append(w.order, "finish")
	return w.Remove(ctx, name)
}

func (w *world) List(context.Context) ([]executor.Container, error) {
	var out []executor.Container
	for name, state := range w.containers {
		out = append(out, executor.Container{Name: name, State: state})
	}
	return out, nil
}

type harness struct {
	*Scaler
	*world
	path string
}

func newHarness(t *testing.T) *harness {
	w := &world{registered: map[string]int64{}, containers: map[string]executor.State{}}
	h := &harness{world: w, path: filepath.Join(t.TempDir(), "test.db")}
	h.restart(t)
	return h
}

// restart replaces the Scaler, as a new process would.
func (h *harness) restart(t *testing.T) {
	t.Helper()
	st, err := store.Open(t.Context(), h.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.Scaler = New(Config{
		Store: st, GitHub: h.world, Runtime: h.world, MaxRunners: 3, Repos: []string{"o/r"},
		Acquire: func(_ context.Context, ids []int64) ([]int64, error) {
			h.acquired = append(h.acquired, ids...)
			return ids, nil
		},
		Log: slog.New(slog.DiscardHandler),
	})
}

func (h *harness) scale(t *testing.T, msg *scaleset.RunnerScaleSetMessage) {
	t.Helper()
	if err := h.Scale(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) live(t *testing.T) []store.Runner {
	t.Helper()
	live, err := h.Store.Live(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return live
}

// row returns "state" or "state/reason".
func (h *harness) row(t *testing.T, name string) string {
	t.Helper()
	db, err := sql.Open("sqlite", h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state, reason string
	if err := db.QueryRow(`SELECT state, reason FROM runners WHERE name=?`, name).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if reason != "" {
		return state + "/" + reason
	}
	return state
}

func assigned(n int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: n}}
}

func job(id string) scaleset.JobMessageBase {
	return scaleset.JobMessageBase{JobID: id, OwnerName: "o", RepositoryName: "r", JobWorkflowRef: "wf"}
}

func started(runner, id string, n int) *scaleset.RunnerScaleSetMessage {
	m := assigned(n)
	m.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: runner, JobMessageBase: job(id)}}
	return m
}

func completed(runner, id string, n int) *scaleset.RunnerScaleSetMessage {
	m := assigned(n)
	m.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: runner, Result: "succeeded", JobMessageBase: job(id)}}
	return m
}

func TestJobLifecycleWithEveryMessageDeliveredTwice(t *testing.T) {
	h := newHarness(t)
	for range 2 {
		h.scale(t, assigned(1))
	}
	live := h.live(t)
	if len(live) != 1 || live[0].State != store.Idle || live[0].GitHubRunnerID != h.registered[live[0].Name] {
		t.Fatalf("after assignment: %+v", live)
	}
	name := live[0].Name
	for range 2 {
		h.scale(t, started(name, "j1", 1))
	}
	live = h.live(t)
	if len(live) != 1 || live[0].State != store.Busy || live[0].Job != (store.Job{ID: "j1", Repo: "o/r", Workflow: "wf"}) {
		t.Fatalf("after JobStarted: %+v", live)
	}
	for range 2 {
		h.scale(t, completed(name, "j1", 0))
	}
	if got := h.row(t, name); got != "done" || len(h.containers) != 0 {
		t.Fatalf("after JobCompleted: %s, containers %v", got, h.containers)
	}
}

func TestRunnerCount(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct{ assigned, want int }{
		{2, 2},
		{10, 3}, // capped at MaxRunners
		{1, 3},  // no scale-down
		{3, 3},  // surplus runners are used first
	} {
		h.scale(t, assigned(c.assigned))
		if got := len(h.live(t)); got != c.want || len(h.containers) != c.want {
			t.Fatalf("assigned=%d: %d live, %d containers, want %d", c.assigned, got, len(h.containers), c.want)
		}
	}
}

func TestNewRunnersDoNotWaitForOldOnes(t *testing.T) {
	h := newHarness(t)
	h.scale(t, assigned(1))
	name := h.live(t)[0].Name
	h.order = nil
	h.scale(t, completed(name, "j1", 1)) // one job done, another waiting
	if !slices.Equal(h.order, []string{"start", "finish"}) {
		t.Fatalf("order = %v, want start then finish", h.order)
	}
}

func TestQuietPollReplacesFailedRunner(t *testing.T) {
	h := newHarness(t)
	h.scale(t, assigned(1))
	name := h.live(t)[0].Name
	if _, err := h.Store.MarkFailed(t.Context(), name, store.Idle, store.ReasonOrphaned); err != nil {
		t.Fatal(err)
	}
	h.scale(t, nil)
	if live := h.live(t); len(live) != 1 || live[0].Name == name {
		t.Fatalf("not replaced: %+v", live)
	}
}

func TestOnlyAllowedReposAreAcquired(t *testing.T) {
	h := newHarness(t)
	msg := assigned(0)
	for i, repo := range []string{"r", "other", "R"} {
		msg.JobAvailableMessages = append(msg.JobAvailableMessages, &scaleset.JobAvailable{
			JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: int64(i), OwnerName: "o", RepositoryName: repo},
		})
	}
	h.scale(t, msg)
	if !slices.Equal(h.acquired, []int64{0, 2}) {
		t.Fatalf("acquired %v, want [0 2]", h.acquired)
	}
}

func TestJobCompletedWithoutJobStarted(t *testing.T) {
	h := newHarness(t)
	h.scale(t, assigned(1))
	name := h.live(t)[0].Name
	h.scale(t, completed(name, "j1", 0))
	if got := h.row(t, name); got != "done" {
		t.Fatalf("got %s, want done", got)
	}
	h.scale(t, completed("", "canceled", 0)) // never reached a runner
}

func TestStartFailureCleansUpAndRetries(t *testing.T) {
	for _, point := range []string{"before register", "before create", "after create"} {
		t.Run(point, func(t *testing.T) {
			h := newHarness(t)
			h.at = func(p string) error {
				if p == point {
					return errors.New("boom")
				}
				return nil
			}
			h.scale(t, assigned(2))
			if len(h.live(t))+len(h.containers)+len(h.registered) != 0 {
				t.Fatalf("left behind: %v %v %v", h.live(t), h.containers, h.registered)
			}
			h.at = nil
			h.scale(t, nil)
			if len(h.live(t)) != 2 {
				t.Fatalf("not retried: %+v", h.live(t))
			}
		})
	}
}

// Kill the process at each point while it starts the second of two runners,
// restart it, and redeliver the message.
func TestCrashWhileStarting(t *testing.T) {
	for _, c := range []struct {
		point string
		kept  bool // the interrupted runner's container was running
	}{
		{"before register", false},
		{"after register", false},
		{"before create", false},
		{"after create", false},
		{"after start", true},
	} {
		t.Run(c.point, func(t *testing.T) {
			h := newHarness(t)
			hits := 0
			h.at = func(p string) error {
				if p == c.point {
					if hits++; hits == 2 {
						panic("crash")
					}
				}
				return nil
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("did not crash")
					}
				}()
				h.Scale(t.Context(), assigned(2))
			}()
			h.at = nil
			var interrupted string
			for _, r := range h.live(t) {
				if r.State == store.Pending {
					interrupted = r.Name
				}
			}

			h.restart(t)
			if err := h.Recover(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := "failed/start_error"
			if c.kept {
				want = "idle"
			}
			if got := h.row(t, interrupted); got != want {
				t.Errorf("interrupted runner is %s, want %s", got, want)
			}

			h.scale(t, assigned(2))
			var names []string
			for _, r := range h.live(t) {
				if r.State != store.Idle {
					t.Errorf("%s is %s", r.Name, r.State)
				}
				names = append(names, r.Name)
			}
			slices.Sort(names)
			// One runner per job, with nothing leaked in Docker or GitHub.
			if len(names) != 2 ||
				!slices.Equal(names, slices.Sorted(maps.Keys(h.containers))) ||
				!slices.Equal(names, slices.Sorted(maps.Keys(h.registered))) {
				t.Errorf("live %v\ncontainers %v\nregistered %v", names, h.containers, h.registered)
			}
		})
	}
}

func TestCrashBeforeRemovingFinishedContainer(t *testing.T) {
	h := newHarness(t)
	h.scale(t, assigned(1))
	name := h.live(t)[0].Name
	h.scale(t, started(name, "j1", 1))
	h.at = func(p string) error {
		if p == "before remove" {
			panic("crash")
		}
		return nil
	}
	func() {
		defer func() { recover() }()
		h.Scale(t.Context(), completed(name, "j1", 0))
	}()
	h.at = nil
	if got := h.row(t, name); got != "done" || len(h.containers) != 1 {
		t.Fatalf("after crash: %s, %v", got, h.containers)
	}
	h.restart(t)
	h.scale(t, completed(name, "j1", 0))
	if len(h.containers) != 0 {
		t.Fatalf("container leaked: %v", h.containers)
	}
}

// A runner that exited while ci-runnerd was down keeps its row, so a waiting
// JobCompleted can still mark it done.
func TestRecoverKeepsExitedRunner(t *testing.T) {
	h := newHarness(t)
	if err := h.Store.Insert(t.Context(), "cir-x"); err != nil {
		t.Fatal(err)
	}
	h.containers["cir-x"] = executor.Exited
	if err := h.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.scale(t, completed("cir-x", "j1", 0))
	if got := h.row(t, "cir-x"); got != "done" {
		t.Fatalf("got %s, want done", got)
	}
}

// queue is a message session holding one message.
type queue struct {
	listener.Client
	msg   *scaleset.RunnerScaleSetMessage
	acked int
	after func()
}

func (q *queue) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &scaleset.RunnerScaleSetStatistic{}}
}

func (q *queue) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	if q.msg == nil {
		return nil, context.Canceled
	}
	m := q.msg
	q.msg = nil
	if q.after != nil {
		q.after()
	}
	return m, nil
}

func (q *queue) DeleteMessage(context.Context, int) error { q.acked++; return nil }

func TestMessageIsAckedOnlyIfTheDatabaseWorks(t *testing.T) {
	for _, broken := range []bool{false, true} {
		h := newHarness(t)
		q := &queue{msg: assigned(1)}
		if broken {
			q.after = func() { h.Store.Close() }
		}
		l, err := listener.New(q, listener.Config{ScaleSetID: 1, MaxRunners: 3})
		if err != nil {
			t.Fatal(err)
		}
		err = l.Run(t.Context(), h.Scaler)
		if want := map[bool]int{false: 1, true: 0}[broken]; q.acked != want {
			t.Errorf("broken=%v: acked %d messages, want %d (err = %v)", broken, q.acked, want, err)
		}
		if broken && errors.Is(err, context.Canceled) {
			t.Error("Run did not report the database error")
		}
	}
}
