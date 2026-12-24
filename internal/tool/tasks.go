package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
)

// Backend is the part of the REST API the tools use; *backend.Client implements it.
type Backend interface {
	GetActiveTasks(ctx context.Context) (backend.ActiveTasks, error)
	GetTaskState(ctx context.Context, id string) (backend.TaskState, error)
	PostTask(ctx context.Context, req backend.TaskRequest) (backend.TaskAck, error)
	CancelTask(ctx context.Context, id string) (backend.TaskAck, error)
	PauseTask(ctx context.Context, id string) (backend.TaskAck, error)
	ResumeTask(ctx context.Context, id string) (backend.TaskAck, error)
	Vertices(ctx context.Context, mapName string) ([]backend.Vertex, error)
	RoutePreview(ctx context.Context, p backend.Pose) (backend.Route, error)
}

// Deps is what the built-in tools need.
type Deps struct {
	BE Backend
	// Robot is the typed robot state, read at the moment a tool runs.
	// ok == false (not warmed up, or stale) blocks everything that moves the robot.
	Robot  func() (inputs.RobotStatus, bool)
	Notify func(message string)

	// A cancel is only a request; the tool polls until the task is terminal so
	// a dispatch right after it is not refused as busy.
	WaitTimeout, WaitPoll time.Duration
}

// ownerMark is in the id of every task the agent dispatches:
// <robot_id>-agent-<unix ms>. It is how the agent tells its own tasks from a
// human's without keeping a file.
const ownerMark = "-agent-"

// Owned reports whether the agent dispatched this task.
func Owned(id string) bool { return strings.Contains(id, ownerMark) }

// Builtin returns the tools that wrap the backend REST API.
func Builtin(d Deps) []Tool {
	idParam := obj(map[string]any{"id": str("the task id")}, "id")
	return []Tool{
		{
			Name:        "list_places",
			Description: "List the named places on the current map.",
			Params:      obj(nil),
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				vs, err := d.places(ctx)
				if err != nil {
					return "", err
				}
				var b strings.Builder
				for _, v := range vs {
					fmt.Fprintf(&b, "%q (%s) at (%.1f, %.1f, %.0f°)\n", v.Name, v.Type, v.X, v.Y, v.Theta)
				}
				if b.Len() == 0 {
					return "the current map has no named places", nil
				}
				return b.String(), nil
			},
		},
		{
			Name:        "find_place",
			Description: "Look up one named place and return its pose as JSON. Give a name, or type CHARGE for the charging dock.",
			Params: obj(map[string]any{
				"name": str("place name, case-insensitive"),
				"type": map[string]any{"type": "string", "enum": []string{"MOVE", "CHARGE"}},
			}),
			Run: d.findPlace,
		},
		{
			Name:        "preview_route",
			Description: "Ask the planner whether a pose is reachable from where the robot is. Does not move the robot.",
			Params:      obj(poseProps(), "x", "y", "theta"),
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				var p backend.Pose
				if err := json.Unmarshal(args, &p); err != nil {
					return "", err
				}
				r, err := d.BE.RoutePreview(ctx, p)
				if err != nil {
					return "", err
				}
				if !r.Reachable {
					return "", fmt.Errorf("not reachable: %s %s", r.Code, r.Message)
				}
				return fmt.Sprintf(`{"reachable":true,"length_m":%.1f}`, r.LengthM), nil
			},
		},
		{
			Name:        "get_task",
			Description: "Get the status of one task and of each of its steps, including why a step failed.",
			Params:      idParam,
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				st, err := d.BE.GetTaskState(ctx, argID(args))
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(st)
				return string(b), nil
			},
		},
		{
			Name:        "cancel_task",
			Description: "Cancel a running or paused task and wait until it has stopped.",
			Params:      idParam,
			Class:       Safer,
			Check:       func(ctx context.Context, args json.RawMessage) error { return canTouch(ctx, argID(args)) },
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				return d.cancelAndWait(ctx, argID(args))
			},
		},
		{
			Name:        "pause_task",
			Description: "Pause a running task. The robot holds until the task is resumed or canceled.",
			Params:      idParam,
			Class:       Safer,
			Check:       func(ctx context.Context, args json.RawMessage) error { return canTouch(ctx, argID(args)) },
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				ack, err := d.BE.PauseTask(ctx, argID(args))
				return ackText(ack), err
			},
		},
		{
			Name:        "resume_task",
			Description: "Resume a paused task. The robot starts moving again.",
			Params:      idParam,
			Class:       Moves,
			Check: func(ctx context.Context, args json.RawMessage) error {
				if err := canTouch(ctx, argID(args)); err != nil {
					return err
				}
				if !FromOperator(ctx) {
					return errors.New("only an operator's command may resume a task")
				}
				return d.robotReady(true)
			},
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				ack, err := d.BE.ResumeTask(ctx, argID(args))
				return ackText(ack), err
			},
		},
		{
			Name: "dispatch_task",
			Description: "Start a task: an ordered list of steps. MOVE and CHARGE need x, y, theta (and z) from find_place; " +
				"SPEAK needs text (English only); WAIT needs seconds; STANDUP and LIEDOWN need nothing. " +
				"Refused while another task is running.",
			Params: obj(map[string]any{
				"steps": map[string]any{
					"type": "array", "minItems": 1,
					"items": obj(stepProps(), "type"),
				},
			}, "steps"),
			Class: Moves,
			Check: func(ctx context.Context, args json.RawMessage) error {
				steps, err := parseSteps(args)
				if err != nil {
					return err
				}
				return d.canDispatch(ctx, steps)
			},
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				steps, err := parseSteps(args)
				if err != nil {
					return "", err
				}
				return d.dispatch(ctx, steps)
			},
		},
		{
			Name:        "speak",
			Description: "Say a sentence through the robot's speaker (English only).",
			Params:      obj(map[string]any{"text": str("what to say")}, "text"),
			Class:       Moves, // it is a task: it takes the robot's single task slot
			Check: func(ctx context.Context, args json.RawMessage) error {
				steps, err := speakSteps(args)
				if err != nil {
					return err
				}
				return d.canDispatch(ctx, steps)
			},
			Run: func(ctx context.Context, args json.RawMessage) (string, error) {
				steps, err := speakSteps(args)
				if err != nil {
					return "", err
				}
				return d.dispatch(ctx, steps)
			},
		},
		{
			Name:        "cancel_own_tasks",
			Description: "Cancel every running task that this agent dispatched (never a human's) and wait until they have stopped.",
			Params:      obj(nil),
			Class:       Safer,
			// The model once called this for a low battery, which would cancel
			// the very charge that is under way.
			Check: func(ctx context.Context, _ json.RawMessage) error {
				if !FromOperator(ctx) && !onLowBattery(ctx) {
					return errors.New("no operator command is waiting")
				}
				return nil
			},
			Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
				list, err := d.BE.GetActiveTasks(ctx)
				if err != nil {
					return "", err
				}
				n := 0
				for _, t := range list.Tasks {
					if !Owned(t.ID) {
						continue
					}
					if _, err := d.cancelAndWait(ctx, t.ID); err != nil {
						return "", err
					}
					n++
				}
				return fmt.Sprintf("canceled %d of the agent's own tasks", n), nil
			},
		},
		{
			Name:        "notify_operator",
			Description: "Tell the human operator something they need to know or decide. Use it when you may not act yourself.",
			Params:      obj(map[string]any{"message": str("one or two plain sentences")}, "message"),
			Run: func(_ context.Context, args json.RawMessage) (string, error) {
				var a struct{ Message string }
				if err := json.Unmarshal(args, &a); err != nil || strings.TrimSpace(a.Message) == "" {
					return "", errors.New("message is required")
				}
				d.Notify(a.Message)
				return "operator notified", nil
			},
		},
	}
}

// step is one step as the model writes it.
type step struct {
	Type    string   `json:"type"`
	X       *float64 `json:"x"`
	Y       *float64 `json:"y"`
	Theta   *float64 `json:"theta"`
	Z       float64  `json:"z"`
	Text    string   `json:"text"`
	Seconds float64  `json:"seconds"`
}

func (s step) drives() bool { return s.Type == "MOVE" || s.Type == "CHARGE" }

func poseProps() map[string]any {
	return map[string]any{
		"x": num("metres, map frame"), "y": num("metres, map frame"),
		"theta": num("heading in degrees, (-180, 180]"), "z": num("ground height of the floor; 0 if unknown"),
	}
}

func stepProps() map[string]any {
	p := poseProps()
	p["type"] = map[string]any{"type": "string", "enum": []string{"MOVE", "CHARGE", "STANDUP", "LIEDOWN", "SPEAK", "WAIT"}}
	p["text"] = str("SPEAK only")
	p["seconds"] = num("WAIT only, at most 3600")
	return p
}

// parseSteps validates the model's steps before anything is sent: the
// arguments are untrusted input.
func parseSteps(args json.RawMessage) ([]step, error) {
	var a struct{ Steps []step }
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("bad arguments: %w", err)
	}
	if len(a.Steps) == 0 {
		return nil, errors.New("steps must not be empty")
	}
	for i, s := range a.Steps {
		var problem string
		switch s.Type {
		case "MOVE", "CHARGE":
			if s.X == nil || s.Y == nil || s.Theta == nil {
				problem = "needs x, y and theta"
			} else if *s.Theta <= -180 || *s.Theta > 180 {
				problem = "theta must be in (-180, 180]"
			}
		case "SPEAK":
			if n := len(strings.TrimSpace(s.Text)); n == 0 || n > 1000 {
				problem = "needs text of 1 to 1000 characters"
			}
		case "WAIT":
			if s.Seconds <= 0 || s.Seconds > 3600 {
				problem = "needs seconds in (0, 3600]"
			}
		case "STANDUP", "LIEDOWN":
		default:
			problem = "unknown type"
		}
		if problem != "" {
			return nil, fmt.Errorf("step %d (%s) %s", i+1, s.Type, problem)
		}
	}
	return a.Steps, nil
}

func speakSteps(args json.RawMessage) ([]step, error) {
	var a struct{ Text string }
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(map[string]any{"steps": []step{{Type: "SPEAK", Text: a.Text}}})
	return parseSteps(b)
}

// robotReady is the part of the guard that reads the robot: it must be in
// AUTO, not locked, and able to move. Policy: ERROR and UNINITIALIZED are
// released by a human only, so the agent has no tool for that and waits.
func (d Deps) robotReady(needPose bool) error {
	st, ok := d.Robot()
	switch {
	case !ok:
		return errors.New("robot state is unavailable or stale")
	case st.Mode != inputs.ModeAuto:
		return fmt.Errorf("robot is in %s mode; the agent only acts in AUTO", st.Mode)
	case inputs.Locked(st.State):
		return fmt.Errorf("robot is %s (%s); only an operator can release it", st.State, st.StateMsg)
	case st.Motion == inputs.MotionEstop || st.Motion == inputs.MotionDamping || st.Motion == inputs.MotionUnknown:
		return fmt.Errorf("robot motion is %s", st.Motion)
	case needPose && !st.PoseValid:
		return errors.New("robot pose is not available")
	}
	return nil
}

// canDispatch is the full guard for starting a task.
func (d Deps) canDispatch(ctx context.Context, steps []step) error {
	needPose := false
	for _, s := range steps {
		needPose = needPose || s.drives()
	}
	if err := d.robotReady(needPose); err != nil {
		return err
	}
	if !FromOperator(ctx) {
		if err := mayActAlone(ctx, steps); err != nil {
			return err
		}
	}
	// Asked live, not read from the task_status sensor: that one lags a poll
	// behind, and a cancel-then-dispatch must see the slot free at once.
	list, err := d.BE.GetActiveTasks(ctx)
	if err != nil {
		return fmt.Errorf("cannot tell whether a task is running: %w", err)
	}
	for _, t := range list.Tasks {
		if st, err := d.BE.GetTaskState(ctx, t.ID); err == nil && backend.Terminal(st.Status) {
			continue // the cached list still shows a task that has just ended
		}
		return fmt.Errorf("task %s is already running; one task at a time", t.ID)
	}
	return nil
}

// mayActAlone is policy: with no operator command waiting, the only task the
// agent may start is the charge its code starts on a low battery. In code, not
// only in the prompt: the model has re-run an old command it read in its memory.
func mayActAlone(ctx context.Context, steps []step) error {
	for _, s := range steps {
		if s.Type != "CHARGE" || !onLowBattery(ctx) {
			return errors.New("no operator command is waiting; the only task that starts by itself is the charge on a low battery")
		}
	}
	return nil
}

// canTouch is policy: the agent never cancels, pauses or resumes a task a
// human dispatched unless a human has just told it to.
func canTouch(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("id is required")
	}
	if Owned(id) || FromOperator(ctx) {
		return nil
	}
	return fmt.Errorf("task %s was dispatched by a human; the agent may only touch it on an operator's command", id)
}

func (d Deps) dispatch(ctx context.Context, steps []step) (string, error) {
	st, ok := d.Robot()
	if !ok {
		return "", errors.New("robot state is unavailable or stale")
	}
	req := backend.TaskRequest{
		ID:   fmt.Sprintf("%s%s%d", st.RobotID, ownerMark, time.Now().UnixMilli()),
		Kind: "task",
		Name: "agent",
	}
	for i, s := range steps {
		bs := backend.Step{ID: fmt.Sprintf("step%d", i+1), Type: s.Type}
		switch s.Type {
		case "MOVE", "CHARGE":
			bs.Params = backend.Pose{X: *s.X, Y: *s.Y, Theta: *s.Theta, Z: s.Z}
			req.MapName = st.Map // refused with map_mismatch if the map changed under us
		case "SPEAK":
			bs.Params = map[string]any{"text": s.Text}
		case "WAIT":
			bs.Params = map[string]any{"seconds": s.Seconds}
		}
		req.Steps = append(req.Steps, bs)
	}
	// Sent once, never retried: a timeout does not mean it was not dispatched.
	ack, err := d.BE.PostTask(ctx, req)
	if err != nil {
		return "", err
	}
	return "dispatched " + ackText(ack), nil
}

// cancelAndWait requests the cancel and polls until the task is terminal.
func (d Deps) cancelAndWait(ctx context.Context, id string) (string, error) {
	if _, err := d.BE.CancelTask(ctx, id); err != nil {
		return "", err
	}
	deadline := time.Now().Add(d.WaitTimeout)
	status := "unknown"
	for {
		if st, err := d.BE.GetTaskState(ctx, id); err == nil {
			status = st.Status
			if backend.Terminal(status) {
				// May be COMPLETED: a run can finish before the cancel lands.
				return fmt.Sprintf("task %s is %s", id, status), nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("cancel of %s was requested but it is still %s after %s", id, status, d.WaitTimeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(d.WaitPoll):
		}
	}
}

func (d Deps) places(ctx context.Context) ([]backend.Vertex, error) {
	st, ok := d.Robot()
	if !ok || st.Map == "" {
		return nil, errors.New("the current map is unknown")
	}
	return d.BE.Vertices(ctx, st.Map)
}

func (d Deps) findPlace(ctx context.Context, args json.RawMessage) (string, error) {
	var a struct{ Name, Type string }
	if err := json.Unmarshal(args, &a); err != nil {
		return "", err
	}
	if a.Name == "" && a.Type == "" {
		return "", errors.New("give a name or a type")
	}
	vs, err := d.places(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, v := range vs {
		if (a.Name == "" || strings.EqualFold(v.Name, strings.TrimSpace(a.Name))) && (a.Type == "" || v.Type == a.Type) {
			b, _ := json.Marshal(map[string]any{"name": v.Name, "x": v.X, "y": v.Y, "theta": v.Theta, "z": v.Z})
			return string(b), nil
		}
		names = append(names, fmt.Sprintf("%q", v.Name))
	}
	return "", fmt.Errorf("no such place; the map has: %s", strings.Join(names, ", "))
}

func argID(args json.RawMessage) string {
	var a struct{ ID string }
	_ = json.Unmarshal(args, &a)
	return a.ID
}

func ackText(a backend.TaskAck) string {
	return fmt.Sprintf("task %s: %s %s", a.ID, a.Status, a.Message)
}
