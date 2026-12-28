// Package memory is what the agent remembers between ticks. The prompt is
// rebuilt from scratch every tick, so anything worth keeping lives here and
// comes back in as a sensor.
//
//   - Log: an append-only event log (actions, robot events). Its tail is the
//     short-term memory; the file is the long-term one. What was said is not
//     here: that is the inbox's conversation.
//   - Notes: standing instructions the operator gave ("stay out of building B").
//
// Both are written by code, never free-form by the model.
package memory

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

// Entry is one remembered event.
type Entry struct {
	Time time.Time `json:"time"`
	Kind string    `json:"kind"` // action | event
	Text string    `json:"text"`
}

// Log is the "memory" sensor.
type Log struct {
	path string
	show int // how many of the latest entries go into the prompt

	mu   sync.Mutex
	tail []Entry
}

// OpenLog loads the tail of the log so a restarted agent still knows what it
// did last. An empty path keeps the log in memory only.
// shortcut: reads the whole file to get the tail and never rotates it; switch
// to SQLite (+ sqlite-vec for recall by meaning) when the file reaches ~100 MB
// or the prompt needs more than the latest few entries.
func OpenLog(path string, show int) (*Log, error) {
	l := &Log{path: path, show: show}
	if path == "" {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil { // a torn last line is skipped, not fatal
			l.keep(e)
		}
	}
	return l, sc.Err()
}

func (l *Log) keep(e Entry) {
	l.tail = append(l.tail, e)
	if len(l.tail) > l.show {
		l.tail = l.tail[len(l.tail)-l.show:]
	}
}

// Append records an event. A failed write is reported but the entry still
// reaches the prompt: losing the file must not make the agent repeat itself.
func (l *Log) Append(kind, text string) error {
	e := Entry{Time: time.Now(), Kind: kind, Text: Clip(text, 300)}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keep(e)
	if l.path == "" {
		return nil
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	_, err = f.Write(append(b, '\n'))
	return err
}

func (l *Log) Name() string { return "memory" }

func (l *Log) Run(ctx context.Context, _ inputs.WakeFunc) error {
	<-ctx.Done()
	return ctx.Err()
}

func (l *Log) Snapshot() inputs.Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.tail) == 0 {
		return inputs.Snapshot{}
	}
	now := time.Now()
	var b strings.Builder
	b.WriteString("what happened recently, oldest first (do not repeat an action that was just done):")
	for _, e := range l.tail {
		fmt.Fprintf(&b, "\n  - %s ago [%s] %s", Age(now.Sub(e.Time)), e.Kind, e.Text)
	}
	return inputs.Snapshot{Text: b.String(), UpdatedAt: now}
}

// Notes is the "standing_instructions" sensor.
type Notes struct {
	path string

	mu    sync.Mutex
	notes []string
}

const maxNotes = 20 // they are in every prompt; keep the list short

func OpenNotes(path string) (*Notes, error) {
	n := &Notes{path: path}
	if path == "" {
		return n, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return n, nil
	}
	if err != nil {
		return nil, err
	}
	return n, json.Unmarshal(b, &n.notes)
}

func (n *Notes) save() error {
	if n.path == "" {
		return nil
	}
	b, _ := json.MarshalIndent(n.notes, "", "  ")
	tmp := n.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, n.path) // atomic: a crash never leaves half a file
}

func (n *Notes) Name() string { return "standing_instructions" }

// List is the operator's standing instructions, oldest first.
func (n *Notes) List() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.notes)
}

func (n *Notes) Run(ctx context.Context, _ inputs.WakeFunc) error {
	<-ctx.Done()
	return ctx.Err()
}

func (n *Notes) Snapshot() inputs.Snapshot {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.notes) == 0 {
		return inputs.Snapshot{}
	}
	var b strings.Builder
	// The second sentence is the rule the agent runs by: without it the model
	// refuses a place the operator has just asked for by name.
	b.WriteString("the operator told you to follow these in what you decide yourself. A request in the operator's newest message outranks them, so carry that request out:")
	for i, note := range n.notes {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, note)
	}
	return inputs.Snapshot{Text: b.String(), UpdatedAt: time.Now()}
}

// Tools lets the model keep and drop standing instructions. Only an
// operator's turn may change them: they steer every later decision.
func (n *Notes) Tools() []tool.Tool {
	operatorOnly := func(ctx context.Context, _ json.RawMessage) error {
		if !tool.FromOperator(ctx) {
			return errors.New("standing instructions change only when the operator asks")
		}
		return nil
	}
	return []tool.Tool{
		{
			Name:        "remember",
			Description: "Keep a standing instruction from the operator so it is followed on every later decision.",
			Params:      json.RawMessage(`{"type":"object","properties":{"text":{"type":"string","description":"the instruction, one sentence"}},"required":["text"]}`),
			Check:       operatorOnly,
			Run: func(_ context.Context, args json.RawMessage) (string, error) {
				var a struct{ Text string }
				if err := json.Unmarshal(args, &a); err != nil || strings.TrimSpace(a.Text) == "" {
					return "", errors.New("text is required")
				}
				n.mu.Lock()
				defer n.mu.Unlock()
				if len(n.notes) >= maxNotes {
					return "", fmt.Errorf("already %d standing instructions; forget one first", maxNotes)
				}
				n.notes = append(n.notes, Clip(a.Text, 300))
				return "remembered", n.save()
			},
		},
		{
			Name:        "forget",
			Description: "Drop a standing instruction by its number.",
			Params:      json.RawMessage(`{"type":"object","properties":{"number":{"type":"integer","description":"its number in the list, from 1"}},"required":["number"]}`),
			Check:       operatorOnly,
			Run: func(_ context.Context, args json.RawMessage) (string, error) {
				var a struct{ Number int }
				_ = json.Unmarshal(args, &a)
				n.mu.Lock()
				defer n.mu.Unlock()
				if a.Number < 1 || a.Number > len(n.notes) {
					return "", fmt.Errorf("no instruction number %d", a.Number)
				}
				n.notes = append(n.notes[:a.Number-1], n.notes[a.Number:]...)
				return "forgotten", n.save()
			},
		},
	}
}

// Clip flattens text to one line and bounds it: it goes into every prompt.
func Clip(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

// Age is how long ago, in the prompt's short form ("40s", "5m", "3h", "2d").
func Age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
