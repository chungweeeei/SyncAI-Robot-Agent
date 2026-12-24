package skill

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

// testReg has stand-ins for the three tools go_to_place uses.
func testReg(reachable, guardOK bool, dispatched *[]string) *tool.Registry {
	reg := tool.NewRegistry(false)
	_ = reg.Add(
		tool.Tool{Name: "find_place", Run: func(_ context.Context, a json.RawMessage) (string, error) {
			if !strings.Contains(string(a), `"Door"`) {
				return "", errors.New("no such place")
			}
			return `{"name":"Door","x":1.5,"y":2,"theta":90,"z":0}`, nil
		}},
		tool.Tool{Name: "preview_route", Run: func(context.Context, json.RawMessage) (string, error) {
			if !reachable {
				return "", errors.New("not reachable: no_valid_path")
			}
			return `{"reachable":true}`, nil
		}},
		tool.Tool{Name: "dispatch_task", Class: tool.Moves,
			Check: func(context.Context, json.RawMessage) error {
				if !guardOK {
					return errors.New("robot is ERROR")
				}
				return nil
			},
			Run: func(_ context.Context, a json.RawMessage) (string, error) {
				*dispatched = append(*dispatched, string(a))
				return "dispatched", nil
			}},
	)
	return reg
}

func load(t *testing.T, reg *tool.Registry, content string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "skills.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(path, reg)
}

// The shipped skills file must load against the real tool names.
func shipped(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../config/skills.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGoToPlace(t *testing.T) {
	run := func(reachable, guardOK bool) (string, error, []string) {
		var dispatched []string
		reg := testReg(reachable, guardOK, &dispatched)
		_ = reg.Add(tool.Tool{Name: "cancel_own_tasks", Class: tool.Safer, Run: func(context.Context, json.RawMessage) (string, error) { return "", nil }})
		if err := load(t, reg, shipped(t)); err != nil {
			t.Fatal(err)
		}
		out, err := reg.Call(context.Background(), "go_to_place", json.RawMessage(`{"name":"Door"}`))
		return out, err, dispatched
	}

	out, err, dispatched := run(true, true)
	if err != nil || len(dispatched) != 1 {
		t.Fatalf("out=%q err=%v dispatched=%v", out, err, dispatched)
	}
	// "${1.x}" must arrive as the number 1.5, not the string "1.5".
	var got struct {
		Steps []struct {
			Type     string
			X, Theta float64
		}
	}
	if err := json.Unmarshal([]byte(dispatched[0]), &got); err != nil || got.Steps[0].X != 1.5 || got.Steps[0].Theta != 90 || got.Steps[0].Type != "MOVE" {
		t.Fatalf("dispatched args = %s (%v)", dispatched[0], err)
	}

	if _, err, dispatched := run(false, true); err == nil || !strings.Contains(err.Error(), "step 2/3 (preview_route)") || len(dispatched) != 0 {
		t.Fatalf("unreachable: want a stop at step 2 and no dispatch, got err=%v dispatched=%v", err, dispatched)
	}
	if _, err, dispatched := run(true, false); err == nil || !strings.Contains(err.Error(), "step 3/3 (dispatch_task)") || !strings.Contains(err.Error(), "refused") || len(dispatched) != 0 {
		t.Fatalf("guard: want a refusal at step 3, got err=%v dispatched=%v", err, dispatched)
	}
}

func TestSkillClassAndMissingParam(t *testing.T) {
	var dispatched []string
	reg := testReg(true, true, &dispatched)
	_ = reg.Add(tool.Tool{Name: "cancel_own_tasks", Class: tool.Safer, Run: func(context.Context, json.RawMessage) (string, error) { return "", nil }})
	if err := load(t, reg, shipped(t)); err != nil {
		t.Fatal(err)
	}
	if s, _ := reg.Get("go_to_place"); s.Class != tool.Moves || !s.Composite {
		t.Fatalf("a skill with a dispatch step must be class Moves, got %+v", s.Class)
	}
	if _, err := reg.Call(context.Background(), "go_to_place", json.RawMessage(`{}`)); err == nil {
		t.Fatal("a missing required parameter must be an error")
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	cases := map[string]string{
		"unknown tool":     `[{"name":"s","description":"d","steps":[{"tool":"nope"}]}]`,
		"undeclared param": `[{"name":"s","description":"d","steps":[{"tool":"find_place","args":{"name":"${who}"}}]}]`,
		"forward step ref": `[{"name":"s","description":"d","steps":[{"tool":"find_place","args":{"name":"${1.x}"}}]}]`,
		"no steps":         `[{"name":"s","description":"d","steps":[]}]`,
		"name clash":       `[{"name":"find_place","description":"d","steps":[{"tool":"preview_route"}]}]`,
		"nested skill":     `[{"name":"a","description":"d","steps":[{"tool":"find_place"}]},{"name":"b","description":"d","steps":[{"tool":"a"}]}]`,
		"not json":         `[`,
	}
	for name, content := range cases {
		var d []string
		if err := load(t, testReg(true, true, &d), content); err == nil {
			t.Errorf("%s: Load accepted a bad file", name)
		}
	}
}
