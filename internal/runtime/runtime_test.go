package runtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
)

type fakeSensor struct {
	inputs.Latest
	runs  atomic.Int32
	fails int32 // the first N runs return an error
	wake  atomic.Value
}

func (f *fakeSensor) Name() string { return "fake" }
func (f *fakeSensor) Run(ctx context.Context, wake inputs.WakeFunc) error {
	f.wake.Store(wake)
	if f.runs.Add(1) <= f.fails {
		return errors.New("boom")
	}
	<-ctx.Done()
	return ctx.Err()
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func opts(hz float64) Options {
	return Options{Hertz: hz, BackoffMin: time.Millisecond, BackoffMax: 4 * time.Millisecond, HealthyAfter: time.Minute}
}

func start(t *testing.T, r *Runtime) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v, want nil on shutdown", err)
			}
		case <-time.After(time.Second):
			t.Error("Run did not return after cancel")
		}
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFuseGolden(t *testing.T) {
	now := time.Date(2006, 1, 2, 15, 4, 0, 0, time.UTC)
	got := Fuse(PromptConfig{SystemPromptBase: " You are a robot dog. ", SystemGovernance: "Never move when ESTOP."},
		now, []string{"robot_state: battery 80%.", "", "task_status: no active task."})
	want := `You are a robot dog.

Governance rules:
Never move when ESTOP.

Current time is Monday, January 2, 2006 at 3:04 PM.

Current observations:
- robot_state: battery 80%.
- task_status: no active task.

Decide whether anything needs doing right now. If nothing does, call no tool and reply with the single word IDLE.`
	if got != want {
		t.Fatalf("prompt:\n%s\n\nwant:\n%s", got, want)
	}
}

func TestTimerTicks(t *testing.T) {
	var n atomic.Int32
	o := opts(200)
	o.OnTick = func(_ context.Context, tk Tick) {
		if tk.Trigger != "timer" {
			t.Errorf("trigger = %q", tk.Trigger)
		}
		n.Add(1)
	}
	start(t, New(nil, PromptConfig{}, quiet(), o))
	waitFor(t, "5 timer ticks", func() bool { return n.Load() >= 5 })
}

// Wakes that arrive while a tick runs are merged into exactly one follow-up
// tick that carries all of their reasons.
func TestWakesCoalesce(t *testing.T) {
	var mu sync.Mutex
	var ticks []Tick
	release := make(chan struct{})
	o := opts(0.001) // no timer ticks during the test
	o.OnTick = func(_ context.Context, tk Tick) {
		mu.Lock()
		ticks = append(ticks, tk)
		first := len(ticks) == 1
		mu.Unlock()
		if first {
			<-release
		}
	}
	r := New(nil, PromptConfig{}, quiet(), o)
	start(t, r)
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(ticks) }

	r.Wake("first")
	waitFor(t, "tick 1", func() bool { return count() == 1 })
	for range 20 {
		r.Wake("burst")
	}
	close(release)
	waitFor(t, "tick 2", func() bool { return count() == 2 })
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(ticks) != 2 || len(ticks[1].Reasons) != 20 || ticks[1].Trigger != "wake" {
		t.Fatalf("want exactly one follow-up tick with 20 reasons, got %d ticks, tick 2 = %+v", len(ticks), ticks[len(ticks)-1])
	}
}

// A preempting wake cancels the running tick's context; other wakes do not.
func TestPreemptCancelsRunningTick(t *testing.T) {
	entered := make(chan struct{}, 4)
	var canceled atomic.Int32
	o := opts(0.001)
	o.Preempt = func(reason string) bool { return reason == "operator" }
	o.OnTick = func(ctx context.Context, tk Tick) {
		entered <- struct{}{}
		if tk.N > 1 {
			return
		}
		select {
		case <-ctx.Done():
			canceled.Add(1)
		case <-time.After(time.Second):
		}
	}
	r := New(nil, PromptConfig{}, quiet(), o)
	start(t, r)

	r.Wake("battery")
	<-entered
	r.Wake("motor_hot") // not a preempting reason
	time.Sleep(10 * time.Millisecond)
	if canceled.Load() != 0 {
		t.Fatal("a non-preempting wake canceled the tick")
	}
	r.Wake("operator")
	waitFor(t, "tick 1 canceled", func() bool { return canceled.Load() == 1 })
	<-entered // the follow-up tick handles the operator's command
}

func TestSensorRestartsWithBackoff(t *testing.T) {
	s := &fakeSensor{fails: 2}
	start(t, New([]inputs.Sensor{s}, PromptConfig{}, quiet(), opts(0.001)))
	waitFor(t, "third run", func() bool { return s.runs.Load() == 3 })
}
