package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return open(t, filepath.Join(t.TempDir(), "test.db"))
}

func insert(t *testing.T, s *Store, name string) {
	t.Helper()
	if err := s.Insert(t.Context(), name); err != nil {
		t.Fatal(err)
	}
}

// check fails the test unless a Mark call returned (want, nil).
func check(t *testing.T, want bool) func(bool, error) {
	return func(got bool, err error) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("got %v, %v; want %v", got, err, want)
		}
	}
}

func stateOf(t *testing.T, s *Store, name string) State {
	t.Helper()
	var state State
	if err := s.db.QueryRow(`SELECT state FROM runners WHERE name=?`, name).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestLifecycleSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s := open(t, path)
	insert(t, s, "r1")
	if err := s.SetGitHubRunnerID(t.Context(), "r1", 42); err != nil {
		t.Fatal(err)
	}
	job := Job{ID: "j1", Repo: "o/r", Workflow: "ci"}
	check(t, true)(s.MarkIdle(t.Context(), "r1"))
	check(t, true)(s.MarkBusy(t.Context(), "r1", job, time.Time{}))

	// A second connection sees the row, as after a restart.
	s = open(t, path)
	live, err := s.Live(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 {
		t.Fatalf("got %d live runners, want 1", len(live))
	}
	r := live[0]
	if r.State != Busy || r.GitHubRunnerID != 42 || r.Job != job || r.CreatedAt.IsZero() || r.StartedAt.IsZero() {
		t.Fatalf("unexpected row: %+v", r)
	}

	check(t, true)(s.MarkDone(t.Context(), "r1", time.Time{}))
	if live, err = s.Live(t.Context()); err != nil || len(live) != 0 {
		t.Fatalf("Live after done = %v, %v; want none", live, err)
	}
	var started, finished int64
	if err := s.db.QueryRow(`SELECT started_at, finished_at FROM runners WHERE name='r1'`).Scan(&started, &finished); err != nil {
		t.Fatal(err)
	}
	if started != r.StartedAt.UnixMilli() || finished < started {
		t.Fatalf("started_at=%d finished_at=%d", started, finished)
	}
}

func TestDuplicateAndLateMessagesAreNoOps(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	insert(t, s, "r1")
	check(t, true)(s.MarkIdle(ctx, "r1"))
	check(t, true)(s.MarkBusy(ctx, "r1", Job{ID: "j1"}, time.Time{}))
	check(t, false)(s.MarkBusy(ctx, "r1", Job{ID: "j2"}, time.Time{})) // JobStarted again
	live, err := s.Live(ctx)
	if err != nil || len(live) != 1 || live[0].Job.ID != "j1" {
		t.Fatalf("Live = %+v, %v; want job j1 unchanged", live, err)
	}
	check(t, true)(s.MarkFailed(ctx, "r1", Busy, ReasonOrphaned))
	check(t, false)(s.MarkDone(ctx, "r1", time.Time{})) // JobCompleted after the grace period
	check(t, false)(s.MarkIdle(ctx, "missing"))
}

// Every Mark method, tried from every state, changes only the rows it should.
func TestOnlyDocumentedMoves(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	states := []State{Pending, Idle, Busy, Done, Failed}
	moves := []struct {
		to   State
		from map[State]bool
		mark func(name string, from State) (bool, error)
	}{
		{Idle, map[State]bool{Pending: true}, func(n string, _ State) (bool, error) { return s.MarkIdle(ctx, n) }},
		{Busy, map[State]bool{Idle: true}, func(n string, _ State) (bool, error) { return s.MarkBusy(ctx, n, Job{}, time.Time{}) }},
		{Done, map[State]bool{Busy: true}, func(n string, _ State) (bool, error) { return s.MarkDone(ctx, n, time.Time{}) }},
		{Failed, map[State]bool{Pending: true, Idle: true, Busy: true}, func(n string, from State) (bool, error) {
			return s.MarkFailed(ctx, n, from, ReasonTimeout)
		}},
	}
	for _, m := range moves {
		for _, from := range states {
			name := fmt.Sprintf("%s-%s", from, m.to)
			reason := Reason("")
			if from == Failed {
				reason = ReasonOrphaned
			}
			if _, err := s.db.Exec(`INSERT INTO runners (name, state, reason, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`,
				name, from, reason); err != nil {
				t.Fatal(err)
			}
			got, err := m.mark(name, from)
			if err != nil || got != m.from[from] {
				t.Errorf("%s -> %s = %v, %v; want %v", from, m.to, got, err, m.from[from])
			}
			want := from
			if m.from[from] {
				want = m.to
			}
			if state := stateOf(t, s, name); state != want {
				t.Errorf("%s -> %s: stored %s, want %s", from, m.to, state, want)
			}
		}
	}
}

func TestInvalidWritesAreErrors(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	insert(t, s, "r1")
	for _, reason := range []Reason{"", "typo"} {
		if _, err := s.MarkFailed(ctx, "r1", Pending, reason); err == nil {
			t.Errorf("MarkFailed with reason %q: want error", reason)
		}
	}
	if err := s.Insert(ctx, "r1"); err == nil {
		t.Error("duplicate Insert: want error")
	}
	if err := s.SetGitHubRunnerID(ctx, "missing", 1); err == nil {
		t.Error("SetGitHubRunnerID on missing runner: want error")
	}
	if state := stateOf(t, s, "r1"); state != Pending {
		t.Errorf("state = %s, want pending", state)
	}
}

// GitHub's times win over the time the message happened to arrive.
func TestJobTimesComeFromTheCaller(t *testing.T) {
	s := newStore(t)
	insert(t, s, "r1")
	start := time.UnixMilli(1_000_000)
	check(t, true)(s.MarkIdle(t.Context(), "r1"))
	check(t, true)(s.MarkBusy(t.Context(), "r1", Job{}, start))
	check(t, true)(s.MarkDone(t.Context(), "r1", start.Add(90*time.Second)))
	var ms int64
	if err := s.db.QueryRow(`SELECT finished_at - started_at FROM runners`).Scan(&ms); err != nil || ms != 90_000 {
		t.Fatalf("run time = %d ms, %v; want 90000", ms, err)
	}
}

// The Scaler (busy -> done) and the reconciler (busy -> failed) race for the
// same runner through separate connections. Exactly one must win.
func TestRaceHasOneWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	scaler, reconciler := open(t, path), open(t, path)
	for i := range 200 {
		name := fmt.Sprintf("r%d", i)
		insert(t, scaler, name)
		check(t, true)(scaler.MarkIdle(t.Context(), name))
		check(t, true)(scaler.MarkBusy(t.Context(), name, Job{}, time.Time{}))

		var wg sync.WaitGroup
		var done, failed bool
		var errDone, errFailed error
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			done, errDone = scaler.MarkDone(t.Context(), name, time.Time{})
		})
		wg.Go(func() {
			<-start
			failed, errFailed = reconciler.MarkFailed(t.Context(), name, Busy, ReasonOrphaned)
		})
		close(start)
		wg.Wait()
		if errDone != nil || errFailed != nil {
			t.Fatal(errDone, errFailed)
		}
		if done == failed {
			t.Fatalf("%s: done=%v failed=%v, want exactly one winner", name, done, failed)
		}
		state := stateOf(t, scaler, name)
		if (state == Done) != done {
			t.Fatalf("%s: stored state %s, but done=%v", name, state, done)
		}
	}
}
