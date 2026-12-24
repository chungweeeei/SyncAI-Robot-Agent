// Package inputs defines how the agent observes the robot and its surroundings.
package inputs

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// WakeFunc asks the runtime to run a tick as soon as possible.
// reason is written to the trace (e.g. "robot_state:estop", "task_status:task_failed").
// Calling it never blocks, and it can be called from any goroutine;
// multiple wakes that arrive while a tick is running are merged into one.
type WakeFunc func(reason string)

// Sensor observes one aspect of the robot or the environment
// and condenses the latest state into a short piece of text the LLM can read.
//
// Push sources (ROS topic, WebSocket) and polling sources (REST) look the same from outside:
// both are a Run loop that keeps the snapshot up to date.
// A sensor that a guard needs to check also provides a typed getter on its concrete type;
// a guard must never parse the Snapshot text.
type Sensor interface {
	// Name identifies this sensor in the prompt and the trace, e.g. "robot_state".
	Name() string

	// Run keeps updating the snapshot until ctx is canceled.
	// If it returns an error, the runtime restarts it with backoff.
	Run(ctx context.Context, wake WakeFunc) error

	// Snapshot returns the latest state. It must be safe for concurrent use
	// and must not block.
	Snapshot() Snapshot
}

// Snapshot is the latest state reported by a sensor.
type Snapshot struct {
	// Text is one or two lines for the prompt; an empty string means there is nothing to report.
	// Field-level warnings (e.g. "driver not responding") also go here.
	Text string

	// UpdatedAt is when this process last received an update from the source, not the source's own timestamp
	// (e.g. the RobotState timestamp is whole seconds on a different clock).
	UpdatedAt time.Time

	// StaleAfter is the longest the source may stay silent before the whole snapshot is unreliable.
	// Zero means it never goes stale.
	StaleAfter time.Duration
}

func (s Snapshot) Stale(now time.Time) bool {
	if s.StaleAfter == 0 {
		return false
	}
	return s.UpdatedAt.IsZero() || now.Sub(s.UpdatedAt) > s.StaleAfter
}

// Render formats the snapshot as a prompt line prefixed with the sensor name.
// It returns "" when there is nothing to report.
func (s Snapshot) Render(name string, now time.Time) string {
	switch {
	case s.Stale(now) && s.UpdatedAt.IsZero():
		return fmt.Sprintf("%s: NO DATA yet — do not rely on it.", name)
	case s.Stale(now):
		age := now.Sub(s.UpdatedAt).Round(time.Second)
		return fmt.Sprintf("%s: STALE (last update %s ago) — do not rely on it.", name, age)
	case s.Text == "":
		return ""
	default:
		return name + ": " + s.Text
	}
}

// Latest is a concurrency-safe container for a sensor snapshot.
// Embed it in a sensor to get Snapshot(); call Set in Run.
type Latest struct {
	StaleAfter time.Duration // set once before Run starts

	mu   sync.RWMutex
	text string
	at   time.Time
}

// Set records the new state text and sets the source's last update time to now.
func (l *Latest) Set(text string) {
	l.mu.Lock()
	l.text, l.at = text, time.Now()
	l.mu.Unlock()
}

// Snapshot returns the latest state.
func (l *Latest) Snapshot() Snapshot {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return Snapshot{Text: l.text, UpdatedAt: l.at, StaleAfter: l.StaleAfter}
}
