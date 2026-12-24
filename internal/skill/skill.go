// Package skill bundles tools into skills: fixed sequences defined in a
// config file and executed by code. The model only picks a skill and fills in
// its parameters; a small model following written steps on its own is not
// reliable, and a half-run sequence leaves the robot in an odd state.
package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

// Def is one skill in the config file.
type Def struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Params      json.RawMessage `json:"params"` // JSON schema of the arguments; optional
	Steps       []StepDef       `json:"steps"`
}

// StepDef is one tool call. A string in Args may hold references:
// ${name} is a skill parameter, ${2.x} is field x of step 2's JSON result.
// A string that is exactly one reference takes the referenced value's type,
// so "${1.x}" becomes a number.
type StepDef struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

var refRe = regexp.MustCompile(`\$\{([^}]+)\}`)

// Load reads the skills file and registers every skill as a tool. Anything
// wrong in the file is an error at startup, not a surprise mid-task.
func Load(path string, reg *tool.Registry) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var defs []Def
	if err := json.Unmarshal(b, &defs); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, d := range defs {
		t, err := compile(d, reg)
		if err != nil {
			return fmt.Errorf("%s: skill %q: %w", path, d.Name, err)
		}
		if err := reg.Add(t); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

func compile(d Def, reg *tool.Registry) (tool.Tool, error) {
	if d.Name == "" || d.Description == "" || len(d.Steps) == 0 {
		return tool.Tool{}, fmt.Errorf("needs a name, a description and at least one step")
	}
	if len(d.Params) == 0 {
		d.Params = json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(d.Params, &schema); err != nil {
		return tool.Tool{}, fmt.Errorf("params is not a JSON schema object: %w", err)
	}

	class := tool.ReadOnly
	steps := make([]any, len(d.Steps))
	for i, s := range d.Steps {
		t, ok := reg.Get(s.Tool)
		switch {
		case !ok:
			return tool.Tool{}, fmt.Errorf("step %d uses unknown tool %q", i+1, s.Tool)
		case t.Composite:
			return tool.Tool{}, fmt.Errorf("step %d uses skill %q; skills do not nest", i+1, s.Tool)
		}
		class = max(class, t.Class)
		if len(s.Args) == 0 {
			s.Args = json.RawMessage("{}")
		}
		if err := json.Unmarshal(s.Args, &steps[i]); err != nil {
			return tool.Tool{}, fmt.Errorf("step %d args: %w", i+1, err)
		}
		for _, m := range refRe.FindAllStringSubmatch(string(s.Args), -1) {
			ref := m[1]
			if n, _, isStep := strings.Cut(ref, "."); isStep {
				if k, err := strconv.Atoi(n); err != nil || k < 1 || k > i {
					return tool.Tool{}, fmt.Errorf("step %d refers to ${%s}, which is not an earlier step", i+1, ref)
				}
			} else if _, declared := schema.Properties[ref]; !declared {
				return tool.Tool{}, fmt.Errorf("step %d refers to ${%s}, which is not a declared parameter", i+1, ref)
			}
		}
	}

	return tool.Tool{
		Name:        d.Name,
		Description: d.Description,
		Params:      d.Params,
		Class:       class,
		Composite:   true,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			vals := map[string]any{}
			if err := json.Unmarshal(args, &vals); err != nil {
				return "", fmt.Errorf("bad arguments: %w", err)
			}
			for _, name := range schema.Required {
				if _, ok := vals[name]; !ok {
					return "", fmt.Errorf("skill %s needs %q", d.Name, name)
				}
			}
			var report strings.Builder
			for i, s := range d.Steps {
				at := fmt.Sprintf("skill %s stopped at step %d/%d (%s)", d.Name, i+1, len(d.Steps), s.Tool)
				resolved, err := resolve(steps[i], vals)
				if err != nil {
					return "", fmt.Errorf("%s: %w", at, err)
				}
				b, _ := json.Marshal(resolved)
				// Every step goes through the registry, so it is guarded and
				// dry-run like a direct call. No retry: a step may have acted.
				out, err := reg.Call(ctx, s.Tool, b)
				if err != nil {
					return "", fmt.Errorf("%s: %w", at, err)
				}
				var fields map[string]any
				if json.Unmarshal([]byte(out), &fields) == nil {
					for k, v := range fields {
						vals[fmt.Sprintf("%d.%s", i+1, k)] = v
					}
				}
				fmt.Fprintf(&report, "step %d (%s): %s\n", i+1, s.Tool, out)
			}
			return report.String(), nil
		},
	}, nil
}

// resolve replaces references in a decoded args tree.
func resolve(v any, vals map[string]any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			r, err := resolve(e, vals)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			r, err := resolve(e, vals)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case string:
		if m := refRe.FindStringSubmatch(x); m != nil && m[0] == x {
			val, ok := vals[m[1]]
			if !ok {
				return nil, fmt.Errorf("${%s} has no value", m[1])
			}
			return val, nil
		}
		var missing string
		s := refRe.ReplaceAllStringFunc(x, func(ref string) string {
			name := ref[2 : len(ref)-1]
			val, ok := vals[name]
			if !ok {
				missing = name
			}
			return fmt.Sprint(val)
		})
		if missing != "" {
			return nil, fmt.Errorf("${%s} has no value", missing)
		}
		return s, nil
	}
	return v, nil
}
