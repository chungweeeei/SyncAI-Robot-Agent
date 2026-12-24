package inputs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
)

// TaskStatusSource is the data source TaskStatus needs; *backend.Client implements it.
type TaskStatusSource interface {
	GetActiveTasks(ctx context.Context) (backend.ActiveTasks, error)
	GetTaskState(ctx context.Context, id string) (backend.TaskState, error)
}

// TaskStatusConfig is the configuration of the task_status sensor.
type TaskStatusConfig struct {
	PollInterval       time.Duration // the backend caches the list for 1.5 s, hence 2 s
	StaleAfter         time.Duration
	FinalLookupRetries int // retries for looking up the final status after a task disappears from the list
	ErrorMsgMaxLen     int // error_msg is truncated before entering the prompt
}

func DefaultTaskStatusConfig() TaskStatusConfig {
	return TaskStatusConfig{
		PollInterval:       2 * time.Second,
		StaleAfter:         10 * time.Second,
		FinalLookupRetries: 3,
		ErrorMsgMaxLen:     160,
	}
}

// ActiveTaskInfo is a running (or paused) task.
type ActiveTaskInfo struct {
	ID, Kind, Name, Source string
	Status                 string        // IN_PROGRESS / PAUSED
	Age                    time.Duration // computed from the backend's as_of, not the local clock
	Step                   string        // e.g. "2/3 (goto_door)"; "" = step details unavailable
	startedAt              time.Time
	misses                 int // failed final status lookups after disappearing from the list
}

// FinishedTask is the most recently ended task. Status "" means the final status could not be found.
type FinishedTask struct {
	ID, Kind, Name string
	Status         string
	Step           string // the step that failed or was canceled; "" = unknown
	ErrorMsg       string
	At             time.Time // when this program saw it end
}

// TaskSummary is the typed task state; the LLM sees the text produced by formatTasks.
type TaskSummary struct {
	Active []ActiveTaskInfo
	Last   *FinishedTask
}

// TaskStatus is the "task_status" sensor: it polls the backend's active_tasks and tasks/{id}.
// It wakes the agent when a task ends, closing the loop.
type TaskStatus struct {
	Latest

	cfg TaskStatusConfig
	src TaskStatusSource

	// The fields below are read and written only in Run's goroutine.
	prev   map[string]ActiveTaskInfo // tasks seen in the previous round
	ended  map[string]bool           // ids judged ended but still listed by the active_tasks cache
	last   *FinishedTask
	online bool
	stale  bool

	curMu sync.RWMutex
	cur   TaskSummary
	curOK bool
}

func NewTaskStatus(src TaskStatusSource, cfg TaskStatusConfig) *TaskStatus {
	return &TaskStatus{
		Latest: Latest{StaleAfter: cfg.StaleAfter},
		cfg:    cfg,
		src:    src,
		ended:  map[string]bool{},
	}
}

func (s *TaskStatus) Name() string { return "task_status" }

// Current returns the typed task state; ok is false if not yet online or stale.
func (s *TaskStatus) Current() (TaskSummary, bool) {
	s.curMu.RLock()
	sum, ok := s.cur, s.curOK
	s.curMu.RUnlock()
	if !ok || s.Snapshot().Stale(time.Now()) {
		return TaskSummary{}, false
	}
	return sum, true
}

// Run implements Sensor. HTTP errors do not end Run; they only let the data go stale.
func (s *TaskStatus) Run(ctx context.Context, wake WakeFunc) error {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		s.poll(ctx, wake)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *TaskStatus) poll(ctx context.Context, wake WakeFunc) {
	now := time.Now()
	list, err := s.src.GetActiveTasks(ctx)
	if err != nil {
		// Do not Set, let the data go stale; wake once at the moment it goes stale.
		if s.online && !s.stale && s.Snapshot().Stale(now) {
			s.stale = true
			wake("task_status:stale")
		}
		return
	}

	var reasons []string
	finish := func(t ActiveTaskInfo, st *backend.TaskState) {
		f := &FinishedTask{ID: t.ID, Kind: t.Kind, Name: t.Name, At: now}
		reason := "task_ended"
		if st != nil {
			f.Status = st.Status
			f.Step, f.ErrorMsg = finalStep(st.Steps, s.cfg.ErrorMsgMaxLen)
			reason = "task_" + strings.ToLower(st.Status)
		}
		s.last = f
		reasons = append(reasons, reason)
	}

	cur := map[string]ActiveTaskInfo{}
	listed := map[string]bool{}
	for _, t := range list.Tasks {
		listed[t.ID] = true
		if s.ended[t.ID] {
			continue
		}
		info := ActiveTaskInfo{
			ID: t.ID, Kind: t.Kind, Name: t.Name, Source: t.Source, Status: t.Status,
			Age: list.AsOf.Sub(t.StartedAt), startedAt: t.StartedAt,
		}
		// A paused task in the list still shows IN_PROGRESS; the real status and steps need the single-task GET.
		if st, err := s.src.GetTaskState(ctx, t.ID); err == nil {
			if backend.Terminal(st.Status) {
				// The live GET learns of the end before the cached list does; record it in ended,
				// otherwise the next round's list still has it and it would be treated as a new task.
				finish(info, &st)
				s.ended[t.ID] = true
				continue
			}
			info.Status = st.Status
			info.Step = currentStep(st.Steps)
		}
		if _, seen := s.prev[t.ID]; !seen {
			reasons = append(reasons, "task_started")
		} else if p := s.prev[t.ID]; p.Status != info.Status {
			switch info.Status {
			case backend.TaskPaused:
				reasons = append(reasons, "task_paused")
			case backend.TaskInProgress:
				reasons = append(reasons, "task_resumed")
			}
		}
		cur[t.ID] = info
	}
	for id := range s.ended {
		if !listed[id] {
			delete(s.ended, id)
		}
	}

	// Tasks in the previous round but not in this one: look up the final status.
	for id, p := range s.prev {
		if _, still := cur[id]; still || s.ended[id] {
			continue
		}
		st, err := s.src.GetTaskState(ctx, id)
		switch {
		case err == nil && backend.Terminal(st.Status):
			finish(p, &st)
		case err == nil:
			cur[id] = p // not ended yet (visibility delay), conservatively keep it
		case errors.Is(err, backend.ErrNotFound) || p.misses+1 >= s.cfg.FinalLookupRetries:
			finish(p, nil)
		default:
			// A transient error must not lose "FAILED at step 2"; look it up again next round.
			p.misses++
			cur[id] = p
		}
	}

	sum := TaskSummary{Last: s.last}
	for _, t := range cur {
		sum.Active = append(sum.Active, t)
	}
	sort.Slice(sum.Active, func(i, j int) bool { return sum.Active[i].startedAt.Before(sum.Active[j].startedAt) })

	s.Set(formatTasks(sum, now))
	s.curMu.Lock()
	s.cur, s.curOK = sum, true
	s.curMu.Unlock()
	s.prev = cur

	switch {
	case !s.online:
		// First time online only builds the baseline: already running tasks do not count as task_started.
		s.online = true
		wake("task_status:online")
	case s.stale:
		s.stale = false
		wake("task_status:recovered")
	default:
		for _, r := range reasons {
			wake("task_status:" + r)
		}
	}
}

// currentStep returns "2/3 (goto_door)": the first step not yet completed.
func currentStep(steps []backend.StepState) string {
	for i, st := range steps {
		if st.Status != backend.TaskCompleted && st.Status != "SKIPPED" {
			return fmt.Sprintf("%d/%d (%s)", i+1, len(steps), st.ID)
		}
	}
	return ""
}

// finalStep returns the step that failed or was canceled, and the cleaned error_msg.
func finalStep(steps []backend.StepState, maxLen int) (step, msg string) {
	for i, st := range steps {
		if st.Status == backend.TaskFailed || st.Status == backend.TaskCanceled {
			msg = strings.Join(strings.Fields(st.ErrorMsg), " ") // newlines would break the prompt layout
			if r := []rune(msg); len(r) > maxLen {
				msg = string(r[:maxLen]) + "…"
			}
			return fmt.Sprintf("%d/%d (%s)", i+1, len(steps), st.ID), msg
		}
	}
	return "", ""
}

// formatTasks produces the text for the LLM (part of the prompt, kept in English).
func formatTasks(sum TaskSummary, now time.Time) string {
	if len(sum.Active) == 0 {
		text := "no active task."
		if f := sum.Last; f != nil {
			text += " Last task " + label(f.ID, f.Name, f.Kind, "")
			if f.Status == "" {
				text += fmt.Sprintf(" ended %s ago, final status unknown.", fmtAge(now.Sub(f.At)))
				return text
			}
			text += fmt.Sprintf(" %s %s ago", f.Status, fmtAge(now.Sub(f.At)))
			if f.Step != "" {
				text += " at step " + f.Step
			}
			if f.Status == backend.TaskFailed && f.ErrorMsg != "" {
				text += ": " + f.ErrorMsg
			}
			text += "."
		}
		return text
	}

	var parts []string
	paused := false
	for _, t := range sum.Active {
		p := label(t.ID, t.Name, t.Kind, "started "+fmtAge(t.Age)+" ago") + " " + t.Status
		if t.Step != "" {
			p += " at step " + t.Step
		} else {
			p += ", step detail unavailable"
		}
		paused = paused || t.Status == backend.TaskPaused
		parts = append(parts, p)
	}
	text := "task " + parts[0]
	if len(parts) > 1 {
		text = fmt.Sprintf("%d active tasks: %s", len(parts), strings.Join(parts, "; "))
	}
	if paused {
		return text + " — robot is holding; do not issue new tasks; it must be resumed or canceled first."
	}
	return text + " — robot is busy; do not issue new tasks."
}

// label returns `"patrol-A" (id robot01-goal-1, goal, started 45s ago)`.
// The id must always appear: the cancel / pause tools need it.
func label(id, name, kind, extra string) string {
	title := name
	if title == "" {
		title = id
	}
	var in []string
	if name != "" {
		in = append(in, "id "+id)
	}
	for _, x := range []string{kind, extra} {
		if x != "" {
			in = append(in, x)
		}
	}
	if len(in) == 0 {
		return fmt.Sprintf("%q", title)
	}
	return fmt.Sprintf("%q (%s)", title, strings.Join(in, ", "))
}

func fmtAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(max(d, 0).Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
