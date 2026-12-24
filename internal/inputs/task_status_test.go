package inputs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
)

// fakeTasks serves active_tasks and tasks/{id} from a mutable table.
type fakeTasks struct {
	mu     sync.Mutex
	listed []string                     // ids in active_tasks
	states map[string]backend.TaskState // answers of tasks/{id}; missing = 404
	down   bool                         // active_tasks answers 502
}

func (f *fakeTasks) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

// asOf is far from the local clock: ages must come from it, not time.Now.
var asOf = time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC)

func newFakeTasks(t *testing.T) (*fakeTasks, *TaskStatus, *wakeLog) {
	f := &fakeTasks{states: map[string]backend.TaskState{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/api/v1/active_tasks" {
			if f.down {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			tasks := []map[string]any{}
			for _, id := range f.listed {
				tasks = append(tasks, map[string]any{
					"id": id, "status": "IN_PROGRESS", "started_at": asOf.Add(-45 * time.Second),
					"source": "DIRECT", "kind": "goal", "name": "patrol-A",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tasks": tasks, "as_of": asOf})
			return
		}
		st, ok := f.states[strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(st)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultTaskStatusConfig()
	cfg.PollInterval, cfg.StaleAfter = 5*time.Millisecond, 60*time.Millisecond
	s := NewTaskStatus(backend.NewClient(srv.URL, time.Second), cfg)
	w := &wakeLog{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Run(ctx, w.wake); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return f, s, w
}

func steps(statuses ...string) []backend.StepState {
	var out []backend.StepState
	for i, st := range statuses {
		s := backend.StepState{ID: "s" + string(rune('1'+i)), Status: st}
		if st == backend.TaskFailed {
			s.ErrorMsg = "nav\ntimeout"
		}
		out = append(out, s)
	}
	return out
}

func TestTaskLifecycle(t *testing.T) {
	f, s, w := newFakeTasks(t)
	text := func() string { return s.Snapshot().Text }
	waitFor(t, "online", func() bool { return w.count("task_status:online") == 1 })
	if text() != "no active task." {
		t.Fatalf("idle text = %q", text())
	}

	const id = "robot01-goal-1"
	f.set(func() {
		f.listed = []string{id}
		f.states[id] = backend.TaskState{ID: id, Status: "IN_PROGRESS", Steps: steps("COMPLETED", "IN_PROGRESS", "PENDING")}
	})
	waitFor(t, "task_started", func() bool { return w.count("task_status:task_started") == 1 })
	want := `task "patrol-A" (id robot01-goal-1, goal, started 45s ago) IN_PROGRESS at step 2/3 (s2) — robot is busy; do not issue new tasks.`
	waitFor(t, "busy text", func() bool { return text() == want })
	if sum, ok := s.Current(); !ok || len(sum.Active) != 1 || sum.Active[0].Age != 45*time.Second {
		t.Fatalf("Current = %+v ok=%v (age must come from as_of)", sum, ok)
	}

	// The list keeps saying IN_PROGRESS while paused; only the single GET knows.
	f.set(func() { st := f.states[id]; st.Status = "PAUSED"; f.states[id] = st })
	waitFor(t, "task_paused", func() bool { return w.count("task_status:task_paused") == 1 })
	if !strings.Contains(text(), "PAUSED") || !strings.Contains(text(), "must be resumed or canceled") {
		t.Fatalf("paused text = %q", text())
	}
	f.set(func() { st := f.states[id]; st.Status = "IN_PROGRESS"; f.states[id] = st })
	waitFor(t, "task_resumed", func() bool { return w.count("task_status:task_resumed") == 1 })

	// The live GET is terminal while the cached list still shows the task:
	// one task_failed, and no second task_started on the next poll.
	f.set(func() {
		f.states[id] = backend.TaskState{ID: id, Status: "FAILED", Steps: steps("COMPLETED", "FAILED", "PENDING")}
	})
	waitFor(t, "task_failed", func() bool { return w.count("task_status:task_failed") == 1 })
	time.Sleep(30 * time.Millisecond)
	if n := w.count("task_status:task_started"); n != 1 {
		t.Fatalf("task_started fired %d times; the ended task was taken for a new one", n)
	}
	if got := text(); !strings.Contains(got, `FAILED`) || !strings.Contains(got, "at step 2/3 (s2): nav timeout.") {
		t.Fatalf("failed text = %q", got)
	}
	if sum, _ := s.Current(); len(sum.Active) != 0 || sum.Last == nil || sum.Last.Status != "FAILED" {
		t.Fatalf("Current after failure = %+v", sum)
	}
}

func TestTaskVanishesAndStale(t *testing.T) {
	f, s, w := newFakeTasks(t)
	waitFor(t, "online", func() bool { return w.count("task_status:online") == 1 })

	const id = "robot01-goal-2"
	f.set(func() {
		f.listed = []string{id}
		f.states[id] = backend.TaskState{ID: id, Status: "IN_PROGRESS"}
	})
	waitFor(t, "task_started", func() bool { return w.count("task_status:task_started") == 1 })
	if !strings.Contains(s.Snapshot().Text, "step detail unavailable") {
		t.Fatalf("no steps: text = %q", s.Snapshot().Text)
	}

	// Gone from the list and unknown to tasks/{id}: ended, final status unknown.
	f.set(func() { f.listed = nil; delete(f.states, id) })
	waitFor(t, "task_ended", func() bool { return w.count("task_status:task_ended") == 1 })
	if !strings.Contains(s.Snapshot().Text, "final status unknown") {
		t.Fatalf("text = %q", s.Snapshot().Text)
	}

	f.set(func() { f.down = true })
	waitFor(t, "stale", func() bool { return w.count("task_status:stale") == 1 })
	if _, ok := s.Current(); ok {
		t.Fatal("Current must not be ok while stale")
	}
	if !strings.Contains(s.Snapshot().Render("task_status", time.Now()), "STALE") {
		t.Fatal("render must say STALE")
	}
	f.set(func() { f.down = false })
	waitFor(t, "recovered", func() bool { return w.count("task_status:recovered") == 1 })
}
