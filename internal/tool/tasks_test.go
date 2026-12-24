package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
)

// fakeBE is an in-memory backend: one map, a set of active tasks.
type fakeBE struct {
	active    []string
	posted    []backend.TaskRequest
	canceled  []string
	reachable bool
}

func (f *fakeBE) GetActiveTasks(context.Context) (backend.ActiveTasks, error) {
	var out backend.ActiveTasks
	for _, id := range f.active {
		out.Tasks = append(out.Tasks, backend.ActiveTask{ID: id, Status: backend.TaskInProgress})
	}
	return out, nil
}
func (f *fakeBE) GetTaskState(_ context.Context, id string) (backend.TaskState, error) {
	for _, a := range f.active {
		if a == id {
			return backend.TaskState{ID: id, Status: backend.TaskInProgress}, nil
		}
	}
	return backend.TaskState{ID: id, Status: backend.TaskCanceled}, nil
}
func (f *fakeBE) PostTask(_ context.Context, r backend.TaskRequest) (backend.TaskAck, error) {
	f.posted = append(f.posted, r)
	return backend.TaskAck{ID: r.ID, Status: "PENDING"}, nil
}
func (f *fakeBE) CancelTask(_ context.Context, id string) (backend.TaskAck, error) {
	f.canceled = append(f.canceled, id)
	for i, a := range f.active {
		if a == id {
			f.active = append(f.active[:i], f.active[i+1:]...)
		}
	}
	return backend.TaskAck{ID: id, Status: "CANCELING"}, nil
}
func (f *fakeBE) PauseTask(_ context.Context, id string) (backend.TaskAck, error) {
	return backend.TaskAck{ID: id, Status: "PAUSING"}, nil
}
func (f *fakeBE) ResumeTask(_ context.Context, id string) (backend.TaskAck, error) {
	return backend.TaskAck{ID: id, Status: "IN_PROGRESS"}, nil
}
func (f *fakeBE) Vertices(context.Context, string) ([]backend.Vertex, error) {
	return []backend.Vertex{
		{Name: "Door", Type: "MOVE", Pose: backend.Pose{X: 1, Y: 2, Theta: 90}},
		{Name: "Dock", Type: "CHARGE", Pose: backend.Pose{X: 5, Y: 6, Theta: 180}},
	}, nil
}
func (f *fakeBE) RoutePreview(context.Context, backend.Pose) (backend.Route, error) {
	if !f.reachable {
		return backend.Route{Code: "no_valid_path", Message: "blocked"}, nil
	}
	return backend.Route{Reachable: true, LengthM: 3.2}, nil
}

func okRobot() inputs.RobotStatus {
	return inputs.RobotStatus{RobotID: "robot01", Mode: "AUTO", Motion: "STAND", State: "IDLE", PoseValid: true, Map: "dp1f", Battery: 80}
}

func newReg(t *testing.T, be *fakeBE, robot *inputs.RobotStatus, dry bool) *Registry {
	t.Helper()
	reg := NewRegistry(dry)
	err := reg.Add(Builtin(Deps{
		BE:          be,
		Robot:       func() (inputs.RobotStatus, bool) { return *robot, robot.Mode != "" },
		Notify:      func(string) {},
		WaitTimeout: time.Second, WaitPoll: time.Millisecond,
	})...)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

const moveArgs = `{"steps":[{"type":"MOVE","x":1,"y":2,"theta":90}]}`

func TestDispatchGuard(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*inputs.RobotStatus, *fakeBE)
		want   string // substring of the refusal; "" = allowed
	}{
		{"ok", func(*inputs.RobotStatus, *fakeBE) {}, ""},
		{"stale", func(r *inputs.RobotStatus, _ *fakeBE) { *r = inputs.RobotStatus{} }, "unavailable or stale"},
		{"manual", func(r *inputs.RobotStatus, _ *fakeBE) { r.Mode = "MANUAL" }, "MANUAL mode"},
		{"estop", func(r *inputs.RobotStatus, _ *fakeBE) { r.Motion = "ESTOP" }, "motion is ESTOP"},
		{"error latched", func(r *inputs.RobotStatus, _ *fakeBE) { r.State = "ERROR" }, "only an operator can release"},
		{"uninitialized", func(r *inputs.RobotStatus, _ *fakeBE) { r.State = "UNINITIALIZED" }, "only an operator can release"},
		{"no pose", func(r *inputs.RobotStatus, _ *fakeBE) { r.PoseValid = false }, "pose is not available"},
		{"busy", func(_ *inputs.RobotStatus, b *fakeBE) { b.active = []string{"robot01-goal-1"} }, "already running"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			be, robot := &fakeBE{}, okRobot()
			c.mutate(&robot, be)
			out, err := newReg(t, be, &robot, false).Call(WithOperator(context.Background()), "dispatch_task", json.RawMessage(moveArgs))
			if c.want == "" {
				if err != nil || len(be.posted) != 1 || !Owned(be.posted[0].ID) || be.posted[0].MapName != "dp1f" {
					t.Fatalf("want one owned dispatch on dp1f, got out=%q err=%v posted=%+v", out, err, be.posted)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || len(be.posted) != 0 {
				t.Fatalf("want refusal containing %q and nothing posted, got err=%v posted=%d", c.want, err, len(be.posted))
			}
		})
	}
}

// Policy: with no operator command waiting nothing starts or resumes, but the
// charge the agent's code starts on a low battery.
func TestActsAloneOnlyToCharge(t *testing.T) {
	const charge = `{"type":"CHARGE","x":5,"y":6,"theta":180}`
	const move = `{"type":"MOVE","x":1,"y":2,"theta":90}`
	alone, low := context.Background(), WithLowBattery(context.Background())
	cases := []struct {
		name, tool, args string
		ctx              context.Context
		allowed          bool
	}{
		{"move", "dispatch_task", `{"steps":[` + move + `]}`, alone, false},
		{"speak", "speak", `{"text":"hello"}`, alone, false},
		{"resume own task", "resume_task", `{"id":"robot01-agent-7"}`, alone, false},
		{"cancel own tasks", "cancel_own_tasks", `{}`, alone, false},
		{"charge the model chose", "dispatch_task", `{"steps":[` + charge + `]}`, alone, false},
		{"low battery: charge", "dispatch_task", `{"steps":[` + charge + `]}`, low, true},
		{"low battery: cancel own tasks", "cancel_own_tasks", `{}`, low, true},
		{"low battery: move then charge", "dispatch_task", `{"steps":[` + move + `,` + charge + `]}`, low, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			be, robot := &fakeBE{}, okRobot()
			reg := newReg(t, be, &robot, false)
			if _, err := reg.Call(c.ctx, c.tool, json.RawMessage(c.args)); (err == nil) != c.allowed || (!c.allowed && len(be.posted) != 0) {
				t.Fatalf("alone: err=%v posted=%d, want allowed=%v", err, len(be.posted), c.allowed)
			}
			if _, err := reg.Call(WithOperator(context.Background()), c.tool, json.RawMessage(c.args)); err != nil {
				t.Fatalf("on an operator's command: %v", err)
			}
		})
	}
}

// Policy: the agent never cancels a human's task on its own; a human's
// command can, and cancel is never blocked by the robot's state.
func TestCancelOwnership(t *testing.T) {
	human, own := `{"id":"robot01-goal-7"}`, `{"id":"robot01-agent-7"}`
	robot := okRobot()
	robot.Motion, robot.State = "ESTOP", "ERROR" // cancel must still work

	be := &fakeBE{active: []string{"robot01-goal-7", "robot01-agent-7"}}
	reg := newReg(t, be, &robot, false)
	if _, err := reg.Call(context.Background(), "cancel_task", json.RawMessage(human)); err == nil || len(be.canceled) != 0 {
		t.Fatalf("autonomous cancel of a human task must be refused, err=%v canceled=%v", err, be.canceled)
	}
	if _, err := reg.Call(context.Background(), "pause_task", json.RawMessage(human)); err == nil {
		t.Fatal("autonomous pause of a human task must be refused")
	}
	if _, err := reg.Call(context.Background(), "cancel_task", json.RawMessage(own)); err != nil {
		t.Fatalf("cancel of own task: %v", err)
	}
	if _, err := reg.Call(WithOperator(context.Background()), "cancel_task", json.RawMessage(human)); err != nil {
		t.Fatalf("operator-commanded cancel of a human task: %v", err)
	}
	if len(be.canceled) != 2 {
		t.Fatalf("canceled = %v, want both", be.canceled)
	}
}

func TestCancelOwnTasksLeavesHumanTasks(t *testing.T) {
	be, robot := &fakeBE{active: []string{"robot01-goal-1", "robot01-agent-2"}}, okRobot()
	if _, err := newReg(t, be, &robot, false).Call(WithOperator(context.Background()), "cancel_own_tasks", nil); err != nil {
		t.Fatal(err)
	}
	if len(be.canceled) != 1 || be.canceled[0] != "robot01-agent-2" {
		t.Fatalf("canceled = %v, want only the agent's task", be.canceled)
	}
}

func TestDryRunChecksButDoesNotAct(t *testing.T) {
	be, robot := &fakeBE{}, okRobot()
	reg := newReg(t, be, &robot, true)
	out, err := reg.Call(WithOperator(context.Background()), "dispatch_task", json.RawMessage(moveArgs))
	if err != nil || out != DryRunResult || len(be.posted) != 0 {
		t.Fatalf("dry run: out=%q err=%v posted=%d", out, err, len(be.posted))
	}
	robot.State = "ERROR"
	if _, err := reg.Call(WithOperator(context.Background()), "dispatch_task", json.RawMessage(moveArgs)); err == nil {
		t.Fatal("a dry run must still show the guard's refusal")
	}
	if out, err := reg.Call(context.Background(), "find_place", json.RawMessage(`{"name":"door"}`)); err != nil || !strings.Contains(out, `"x":1`) {
		t.Fatalf("read-only tools run for real in a dry run: out=%q err=%v", out, err)
	}
}

func TestParseStepsRejectsBadInput(t *testing.T) {
	for _, args := range []string{
		`{"steps":[]}`,
		`{"steps":[{"type":"MOVE","x":1}]}`,
		`{"steps":[{"type":"MOVE","x":1,"y":2,"theta":270}]}`,
		`{"steps":[{"type":"SPEAK"}]}`,
		`{"steps":[{"type":"WAIT","seconds":99999}]}`,
		`{"steps":[{"type":"FLY"}]}`,
		`not json`,
	} {
		if _, err := parseSteps(json.RawMessage(args)); err == nil {
			t.Errorf("parseSteps(%s) = nil error", args)
		}
	}
}

func TestUnknownToolAndBadJSON(t *testing.T) {
	be, robot := &fakeBE{}, okRobot()
	reg := newReg(t, be, &robot, false)
	if _, err := reg.Call(context.Background(), "self_destruct", nil); err == nil {
		t.Fatal("unknown tool must be an error")
	}
	if _, err := reg.Call(context.Background(), "get_task", json.RawMessage(`{`)); err == nil {
		t.Fatal("invalid JSON arguments must be an error")
	}
	if err := reg.Add(Tool{Name: "get_task"}); err == nil {
		t.Fatal("duplicate registration must be an error")
	}
}
