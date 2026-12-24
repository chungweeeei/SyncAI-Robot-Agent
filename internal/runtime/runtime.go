// Package runtime is the agent's main loop: sensors update in the background,
// a timer or a sensor's wake triggers a tick, and each tick rebuilds the prompt.
package runtime

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
)

// Tick is one decision opportunity handed to OnTick.
type Tick struct {
	N       uint64
	At      time.Time
	Trigger string   // "timer" | "wake"
	Reasons []string // all wake reasons merged into this tick
	Prompt  string
}

// Options is the runtime configuration.
type Options struct {
	Hertz float64 // base rate: without wakes, the longest idle interval is 1/Hertz

	// A sensor is restarted with backoff after its Run returns; backoff resets only if this run lasted longer than HealthyAfter,
	// otherwise a sensor that dies instantly every time is forever restarted at BackoffMin.
	BackoffMin, BackoffMax, HealthyAfter time.Duration

	// OnTick runs synchronously in the loop's goroutine; ticks never overlap.
	// ctx is canceled on shutdown, or when a wake for which Preempt returns true arrives during the tick.
	OnTick func(ctx context.Context, t Tick)

	// Preempt reports whether this wake reason should interrupt the tick in progress (e.g. a human issued a new command).
	Preempt func(reason string) bool
}

func DefaultOptions() Options {
	return Options{Hertz: 1.0 / 30, BackoffMin: time.Second, BackoffMax: 30 * time.Second, HealthyAfter: time.Minute}
}

type Runtime struct {
	sensors []inputs.Sensor
	prompt  PromptConfig
	log     *slog.Logger
	opts    Options

	// Invariant: wakeCh has a signal ⇔ reasons is not empty. Both are handled under the same lock,
	// otherwise a reason would be recorded one tick late, or there would be an extra empty tick with no reason.
	mu         sync.Mutex
	reasons    []string
	wakeCh     chan struct{}
	cancelTick context.CancelFunc // not nil only while a tick is running
}

func New(sensors []inputs.Sensor, prompt PromptConfig, log *slog.Logger, opts Options) *Runtime {
	return &Runtime{sensors: sensors, prompt: prompt, log: log, opts: opts, wakeCh: make(chan struct{}, 1)}
}

// Wake satisfies inputs.WakeFunc: never blocks, can be called from any goroutine.
func (r *Runtime) Wake(reason string) {
	r.mu.Lock()
	r.reasons = append(r.reasons, reason)
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
	if r.cancelTick != nil && r.opts.Preempt != nil && r.opts.Preempt(reason) {
		r.cancelTick()
	}
	r.mu.Unlock()
}

func (r *Runtime) takeReasons() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	rs := r.reasons
	r.reasons = nil
	select {
	case <-r.wakeCh: // consume the signal belonging to this batch of reasons
	default:
	}
	return rs
}

// Run runs until ctx is canceled; it returns nil on normal shutdown and waits for all sensor goroutines to finish.
// It does not tick immediately on start: the sensors' *:online wakes bring the first tick.
func (r *Runtime) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, s := range r.sensors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.supervise(ctx, s)
		}()
	}

	interval := time.Duration(float64(time.Second) / r.opts.Hertz)
	// A single Timer, Reset after each tick, not a Ticker: otherwise a base tick would follow right after a wake tick.
	timer := time.NewTimer(interval)
	defer timer.Stop()
	var n uint64
	for {
		trigger := "timer"
		select {
		case <-ctx.Done():
			wg.Wait()
			return nil
		case <-timer.C:
		case <-r.wakeCh:
			trigger = "wake"
		}
		n++
		r.tick(ctx, n, trigger, r.takeReasons())
		timer.Reset(interval)
	}
}

func (r *Runtime) tick(ctx context.Context, n uint64, trigger string, reasons []string) {
	now := time.Now()
	obs := make([]string, 0, len(r.sensors))
	for _, s := range r.sensors {
		obs = append(obs, s.Snapshot().Render(s.Name(), now)) // all sensors use the same now
	}
	t := Tick{N: n, At: now, Trigger: trigger, Reasons: reasons, Prompt: Fuse(r.prompt, now, obs)}

	tctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancelTick = cancel
	r.mu.Unlock()
	if r.opts.OnTick != nil {
		r.opts.OnTick(tctx, t)
	}
	r.mu.Lock()
	r.cancelTick = nil
	r.mu.Unlock()
	cancel()
	r.log.Info("tick", "n", n, "trigger", trigger, "reasons", reasons, "took", time.Since(now).Round(time.Millisecond))
}

// supervise keeps a sensor running, restarting it with exponential backoff when Run returns.
func (r *Runtime) supervise(ctx context.Context, s inputs.Sensor) {
	backoff := r.opts.BackoffMin
	for {
		start := time.Now()
		err := s.Run(ctx, r.Wake)
		if ctx.Err() != nil {
			return
		}
		// Returning nil while ctx is not done violates the contract; restart all the same.
		if time.Since(start) > r.opts.HealthyAfter {
			backoff = r.opts.BackoffMin
		}
		r.log.Error("sensor stopped; restarting", "sensor", s.Name(), "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, r.opts.BackoffMax)
	}
}
