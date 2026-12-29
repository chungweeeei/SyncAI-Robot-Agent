// Package tool defines what the agent can do: named functions with a JSON
// schema the model fills in. A tool does not care how it reaches the robot
// (REST today), so other transports can be added without touching the runtime.
package tool

import (
	"context"
	"encoding/json"
	"fmt"
)

// Class decides how a tool is guarded.
type Class int

const (
	ReadOnly Class = iota // changes nothing on the robot; also runs in dry-run
	Safer                 // makes things safer (cancel, pause): never blocked by robot state
	Moves                 // can make the robot move: needs the full guard
)

// Tool is one function the model can call.
type Tool struct {
	Name        string
	Description string
	Params      json.RawMessage // JSON schema of the arguments object
	Class       Class

	// Check is the guard. It runs before the dry-run decision, so a dry run
	// shows refusals too. It must read live state, not what the tick started with.
	Check func(ctx context.Context, args json.RawMessage) error
	Run   func(ctx context.Context, args json.RawMessage) (string, error)

	// Composite marks a skill: its steps go through Call one by one and are
	// guarded and dry-run individually, so the skill itself is neither.
	Composite bool
}

// Registry holds the tools and is the only way to run one.
type Registry struct {
	// DryRun makes every tool that is not ReadOnly report what it would do instead of doing it.
	DryRun bool

	tools map[string]Tool
	order []string
}

func NewRegistry(dryRun bool) *Registry {
	return &Registry{DryRun: dryRun, tools: map[string]Tool{}}
}

func (r *Registry) Add(tools ...Tool) error {
	for _, t := range tools {
		if _, dup := r.tools[t.Name]; dup {
			return fmt.Errorf("tool %q registered twice", t.Name)
		}
		r.tools[t.Name] = t
		r.order = append(r.order, t.Name)
	}
	return nil
}

func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// Schemas returns the tools in the OpenAI "tools" format, in registration order.
func (r *Registry) Schemas() []json.RawMessage {
	out := make([]json.RawMessage, 0, len(r.order))
	for _, name := range r.order {
		t := r.tools[name]
		b, _ := json.Marshal(map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.Params,
			},
		})
		out = append(out, b)
	}
	return out
}

// DryRunResult is what a state-changing tool answers in a dry run.
const DryRunResult = "DRY-RUN: allowed by the guard but not executed."

// Call guards and runs a tool. The error text goes back to the model, so it
// says what was refused and why.
func (r *Registry) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := r.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if !json.Valid(args) {
		return "", fmt.Errorf("arguments of %s are not valid JSON", name)
	}
	if t.Composite {
		return t.Run(ctx, args)
	}
	if t.Check != nil {
		if err := t.Check(ctx, args); err != nil {
			return "", fmt.Errorf("refused: %w", err)
		}
	}
	if r.DryRun && t.Class != ReadOnly {
		return DryRunResult, nil
	}
	return t.Run(ctx, args)
}

type operatorKey struct{}

// WithOperator marks ctx as acting on a command a human just gave. Only such
// a turn may touch a task a human dispatched, resume one, or start one; a
// charge on a low battery (WithLowBattery) is the exception.
func WithOperator(ctx context.Context) context.Context {
	return context.WithValue(ctx, operatorKey{}, true)
}

type lowBatteryKey struct{}

// WithLowBattery marks ctx as the charge the agent's code starts on a low
// battery. A turn the model decides never carries it.
func WithLowBattery(ctx context.Context) context.Context {
	return context.WithValue(ctx, lowBatteryKey{}, true)
}

func onLowBattery(ctx context.Context) bool {
	v, _ := ctx.Value(lowBatteryKey{}).(bool)
	return v
}

func FromOperator(ctx context.Context) bool {
	v, _ := ctx.Value(operatorKey{}).(bool)
	return v
}

// obj builds the JSON schema of an arguments object.
func obj(props map[string]any, required ...string) json.RawMessage {
	if required == nil {
		required = []string{}
	}
	b, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required})
	return b
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
