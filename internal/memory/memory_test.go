package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

func TestLogSurvivesRestartAndKeepsTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "episodes.jsonl")
	l, err := OpenLog(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"one", "two", "three", "four\nwith a newline"} {
		if err := l.Append("action", s); err != nil {
			t.Fatal(err)
		}
	}
	// A torn last line (power cut mid-write) must not stop the agent from starting.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(`{"time":"2026-`)
	f.Close()

	l, err = OpenLog(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	text := l.Snapshot().Text
	if strings.Contains(text, "] one") || !strings.Contains(text, "two") || !strings.Contains(text, "[action] four with a newline") {
		t.Fatalf("want the last 3 entries, flattened to one line each; got %q", text)
	}
}

func TestNotesOperatorOnlyAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.json")
	n, err := OpenNotes(path)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry(false)
	_ = reg.Add(n.Tools()...)
	args := json.RawMessage(`{"text":"stay out of building B"}`)

	if _, err := reg.Call(context.Background(), "remember", args); err == nil {
		t.Fatal("the model must not write standing instructions on its own")
	}
	op := tool.WithOperator(context.Background())
	if _, err := reg.Call(op, "remember", args); err != nil {
		t.Fatal(err)
	}

	n, err = OpenNotes(path)
	if err != nil || !strings.Contains(n.Snapshot().Text, "1. stay out of building B") {
		t.Fatalf("after reopen: %q (%v)", n.Snapshot().Text, err)
	}
	reg = tool.NewRegistry(false)
	_ = reg.Add(n.Tools()...)
	if _, err := reg.Call(op, "forget", json.RawMessage(`{"number":2}`)); err == nil {
		t.Fatal("forgetting a number that does not exist must be an error")
	}
	if _, err := reg.Call(op, "forget", json.RawMessage(`{"number":1}`)); err != nil || n.Snapshot().Text != "" {
		t.Fatalf("forget: %v, text %q", err, n.Snapshot().Text)
	}
}
