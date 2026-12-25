package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inbox"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/llm"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/memory"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/runtime"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

// scripted answers each Chat call with the next reply; the last one repeats.
type scripted struct {
	replies []llm.Message
	calls   int
	seen    [][]llm.Message
}

func (s *scripted) Chat(_ context.Context, msgs []llm.Message, _ []json.RawMessage) (llm.Message, error) {
	s.seen = append(s.seen, msgs)
	i := min(s.calls, len(s.replies)-1)
	s.calls++
	return s.replies[i], nil
}

func callMsg(name, args string) llm.Message {
	var tc llm.ToolCall
	tc.ID, tc.Type = "c1", "function"
	tc.Function.Name, tc.Function.Arguments = name, args
	return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}
}

type fixture struct {
	*Agent
	llm      *scripted
	box      *inbox.Inbox
	canceled []string
	trace    bytes.Buffer
}

// newFixture has one cancel_task tool that applies the real ownership rule:
// only the agent's own tasks, unless the turn acts on an operator's command.
func newFixture(t *testing.T, replies ...llm.Message) *fixture {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := &fixture{llm: &scripted{replies: replies}, box: inbox.New("", "", false, log)}
	reg := tool.NewRegistry(false)
	_ = reg.Add(tool.Tool{
		Name: "cancel_task", Class: tool.Safer,
		Check: func(ctx context.Context, a json.RawMessage) error {
			if !tool.Owned(idOf(a)) && !tool.FromOperator(ctx) {
				return errors.New("a human's task")
			}
			return nil
		},
		Run: func(_ context.Context, a json.RawMessage) (string, error) {
			f.canceled = append(f.canceled, idOf(a))
			return "canceled", nil
		},
	})
	mem, _ := memory.OpenLog("", 10)
	f.Agent = &Agent{
		LLM: f.llm, Tools: reg, Inbox: f.box, Mem: mem, Log: log, Trace: &f.trace, MaxRounds: 5,
		ActiveTasks: func(context.Context) ([]string, error) { return []string{"robot01-goal-1"}, nil },
	}
	return f
}

func idOf(a json.RawMessage) string {
	var v struct{ ID string }
	_ = json.Unmarshal(a, &v)
	return v.ID
}

func say(t *testing.T, box *inbox.Inbox, text string) {
	t.Helper()
	req, _ := json.Marshal(map[string]string{"text": text})
	rec := httptest.NewRecorder()
	box.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/command", bytes.NewReader(req)))
	if rec.Code != 202 {
		t.Fatalf("POST /command = %d", rec.Code)
	}
}

// agentLines is what the agent has said in the conversation, oldest first.
func agentLines(t *testing.T, box *inbox.Inbox) []string {
	t.Helper()
	rec := httptest.NewRecorder()
	box.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/conversation", nil))
	var c inbox.Conversation
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatalf("GET /conversation: %v in %s", err, rec.Body)
	}
	var out []string
	for _, e := range c.Entries {
		if e.Role == inbox.RoleAgent {
			out = append(out, e.Text)
		}
	}
	return out
}

func tick() runtime.Tick { return runtime.Tick{N: 1, Trigger: "wake", Prompt: "PROMPT"} }

func TestIdleTickCallsNoTool(t *testing.T) {
	f := newFixture(t, llm.Message{Role: "assistant", Content: "IDLE"})
	f.OnTick(context.Background(), tick())
	if f.llm.calls != 1 || len(f.canceled) != 0 {
		t.Fatalf("calls=%d canceled=%v", f.llm.calls, f.canceled)
	}
	if !strings.Contains(f.trace.String(), `"prompt":"PROMPT"`) {
		t.Fatalf("trace = %s", f.trace.String())
	}
}

// A model that keeps calling tools is stopped after MaxRounds.
func TestToolLoopStopsAtMaxRounds(t *testing.T) {
	f := newFixture(t, callMsg("cancel_task", `{"id":"robot01-agent-1"}`))
	f.OnTick(context.Background(), tick())
	if f.llm.calls != 5 || len(f.canceled) != 5 {
		t.Fatalf("llm calls=%d tool runs=%d, want 5 and 5", f.llm.calls, len(f.canceled))
	}
	// The tool result is fed back to the model.
	last := f.llm.seen[1]
	if got := last[len(last)-1]; got.Role != "tool" || got.Content != "canceled" || got.ToolCallID != "c1" {
		t.Fatalf("tool message = %+v", got)
	}
}

// "stop" never reaches the model, cancels a human's task, and is consumed.
func TestStopFastPath(t *testing.T) {
	for _, word := range []string{"stop", " Stop! ", "停止", "取消"} {
		f := newFixture(t, llm.Message{Content: "IDLE"})
		say(t, f.box, word)
		f.OnTick(context.Background(), tick())
		if f.llm.calls != 0 || len(f.canceled) != 1 || f.canceled[0] != "robot01-goal-1" || len(f.box.Pending()) != 0 {
			t.Fatalf("%q: llm calls=%d canceled=%v pending=%d", word, f.llm.calls, f.canceled, len(f.box.Pending()))
		}
	}
	if fastVerb("stop by the kitchen") != "" || fastVerb("go to the door") != "" {
		t.Fatal("only an exact stop word takes the fast path")
	}
}

// Policy 3: the same model output cancels a human's task only on a turn that
// acts on an operator's command.
func TestOnlyOperatorTurnTouchesHumanTask(t *testing.T) {
	reply := []llm.Message{callMsg("cancel_task", `{"id":"robot01-goal-1"}`), {Content: "done"}}

	auto := newFixture(t, reply...)
	auto.OnTick(context.Background(), tick())
	if len(auto.canceled) != 0 {
		t.Fatalf("autonomous turn canceled a human's task: %v", auto.canceled)
	}
	if msgs := auto.llm.seen[1]; !strings.HasPrefix(msgs[len(msgs)-1].Content, "ERROR: refused") {
		t.Fatalf("the refusal must go back to the model, got %q", msgs[len(msgs)-1].Content)
	}

	human := newFixture(t, reply...)
	say(t, human.box, "cancel the patrol and come back")
	human.OnTick(context.Background(), tick())
	if len(human.canceled) != 1 || len(human.box.Pending()) != 0 {
		t.Fatalf("operator turn: canceled=%v pending=%d", human.canceled, len(human.box.Pending()))
	}
}

// A turn that is preempted leaves the command pending for the next tick.
func TestPreemptedTurnKeepsCommandPending(t *testing.T) {
	f := newFixture(t, callMsg("cancel_task", `{"id":"robot01-agent-1"}`))
	say(t, f.box, "go to the door")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.OnTick(ctx, tick())
	if len(f.box.Pending()) != 1 {
		t.Fatal("a preempted turn must not mark the command handled")
	}
}

// A low battery starts the charge without the model: once per level, never over
// a human's task, and again after the robot has been charged.
func TestChargesOnLowBattery(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "IDLE"})
	robot := inputs.RobotStatus{Mode: inputs.ModeAuto, State: "IDLE"}
	var active []string
	var fail error
	starts := 0
	_ = f.Tools.Add(tool.Tool{Name: "return_to_charge", Run: func(context.Context, json.RawMessage) (string, error) {
		starts++
		return "dispatched", fail
	}})
	f.Robot = func() (inputs.RobotStatus, bool) { return robot, true }
	f.ChargeLevels = []int{30, 20, 10}
	f.ActiveTasks = func(context.Context) ([]string, error) { return active, nil }

	step := func(name string, battery, want int) {
		t.Helper()
		robot.Battery = battery
		f.OnTick(context.Background(), tick())
		if starts != want {
			t.Fatalf("%s: %d charges started, want %d", name, starts, want)
		}
	}
	step("not low", 31, 0)
	step("no telemetry", 0, 0)
	active = []string{"robot01-goal-1"}
	step("a human's task is running", 30, 0)
	active, robot.State = nil, inputs.StateError
	step("error latched", 30, 0)
	robot.State, fail = "IDLE", errors.New("no such place")
	step("could not start", 30, 1)
	fail = nil
	step("tried again, as nothing was started", 30, 2)
	active = []string{"robot01-agent-1"}
	step("the charge is under way", 29, 2)
	active = nil
	step("it failed: not again at this level", 25, 2)
	step("a level lower", 20, 3)
	robot.State = inputs.StateCharging
	step("on the charger", 9, 3)
	step("charged", 80, 3)
	robot.State = "IDLE"
	step("low again", 30, 4)
}

// Every command gets exactly one answer in the conversation, whether or not
// the model ends its turn with words: a console shows the operator's line, and
// silence after it reads as a command that was lost.
func TestEveryCommandIsAnswered(t *testing.T) {
	silent := llm.Message{Role: "assistant", Content: "IDLE"}
	for name, tc := range map[string]struct {
		replies []llm.Message
		want    string
	}{
		"the model's own words":       {[]llm.Message{{Role: "assistant", Content: "The battery is at 89%."}}, "The battery is at 89%."},
		"acted, then said nothing":    {[]llm.Message{callMsg("cancel_task", `{"id":"robot01-goal-1"}`), silent}, "cancel_task: canceled"},
		"did nothing and said so":     {[]llm.Message{silent}, "I did nothing for that, and have nothing to report."},
		"acted, and an empty content": {[]llm.Message{callMsg("cancel_task", `{"id":"robot01-goal-1"}`), {Role: "assistant"}}, "cancel_task: canceled"},
	} {
		f := newFixture(t, tc.replies...)
		say(t, f.box, "do the thing")
		f.OnTick(context.Background(), tick())
		if got := agentLines(t, f.box); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: the agent said %q, want one line %q", name, got, tc.want)
		}
	}
}

// A turn nobody asked for stays silent: the fallback is an answer, not a log.
func TestUnpromptedTurnSaysNothing(t *testing.T) {
	f := newFixture(t, callMsg("cancel_task", `{"id":"robot01-agent-1"}`), llm.Message{Role: "assistant", Content: "IDLE"})
	f.OnTick(context.Background(), tick())
	if got := agentLines(t, f.box); len(got) != 0 {
		t.Fatalf("the agent said %q with no command waiting", got)
	}
}

func TestUnspokenLeavesTheModelsOwnAnswerAlone(t *testing.T) {
	calls := []call{{Name: "notify_operator", Result: "operator notified"}, {Name: "list_places", Result: "A\nB"}}
	if got := unspoken(calls); got != "" {
		t.Fatalf("unspoken = %q, want nothing: notify_operator was the answer", got)
	}
	// A skill's result is a line per step; the last is how it ended.
	if got := unspoken([]call{{Name: "go_to_place", Result: "step 1: found\nstep 2: dispatched robot01-agent-7\n"}}); got != "go_to_place: step 2: dispatched robot01-agent-7" {
		t.Fatalf("unspoken = %q", got)
	}
}
