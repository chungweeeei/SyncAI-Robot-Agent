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
	box, _ := inbox.New("", "", false, "", log)
	f := &fixture{llm: &scripted{replies: replies}, box: box}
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
		Standing:    func() []string { return nil },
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
	for _, word := range []string{"stop", " Stop! ", "停止", "取消", "please cancel the current task", "取消目前的任務"} {
		f := newFixture(t, llm.Message{Content: "IDLE"})
		say(t, f.box, word)
		f.OnTick(context.Background(), tick())
		if f.llm.calls != 0 || len(f.canceled) != 1 || f.canceled[0] != "robot01-goal-1" || len(f.box.Pending()) != 0 {
			t.Fatalf("%q: llm calls=%d canceled=%v pending=%d", word, f.llm.calls, f.canceled, len(f.box.Pending()))
		}
	}
}

// A stop said as a sentence is as fast as the word; one that is refused, asked
// about, or only part of the message is the model's to read.
func TestFastVerb(t *testing.T) {
	for verb, texts := range map[string][]string{
		"cancel": {"stop", "Cancel the current task.", "please cancel the current task", "can you stop the robot?", "stop moving now",
			"cancel all tasks", "停", "停下來！", "取消目前的任務", "請取消目前正在執行的任務", "幫我把目前的任務取消", "取消任務吧", "讓機器人停下來", "立刻停止"},
		"pause": {"pause", "hold on", "please pause the current task", "暫停", "停一下", "請暫停目前的任務", "先暫停一下", "把任務暫停"},
		"": {"", "stop by the kitchen", "go to the door", "don't stop", "do not cancel the task", "stop?", "did you cancel the task?",
			"cancel the current task and go to B", "stop charging", "cancel the task to A", "hold the door", "不要停", "不要取消任務", "取消了嗎？",
			"停了嗎", "取消目前的任務，然後去 B", "停在 B 點", "為什麼停下來", "任務取消了", "取消剛剛說的話", "resume the task", "繼續"},
	} {
		for _, text := range texts {
			if got := fastVerb(text); got != verb {
				t.Errorf("fastVerb(%q) = %q, want %q", text, got, verb)
			}
		}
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

// An operator's turn ends by rule once it is answered or carried out, and the
// text beside that tool call, the model's notes, is not shown as the answer.
func TestOperatorTurnEndsOnceSettled(t *testing.T) {
	noted := func(name, args string) llm.Message {
		m := callMsg(name, args)
		m.Content = "my notes"
		return m
	}
	for name, tc := range map[string]struct {
		first llm.Message
		calls int
		want  string
	}{
		"sent the robot off": {noted("go_to_place", `{"name":"B"}`), 1, "Going to B."},
		"only canceled":      {noted("cancel_task", `{"id":"robot01-goal-1"}`), 2, "cancel_task: canceled"},
		"answered":           {noted("notify_operator", `{"message":"89%"}`), 1, "89%"},
		"only looked":        {noted("look", `{}`), 2, "look: seen"},
		"the call failed":    {noted("nope", `{}`), 2, `nope: ERROR: unknown tool "nope"`},
	} {
		f := newFixture(t, tc.first, llm.Message{Role: "assistant", Content: "IDLE"})
		_ = f.Tools.Add(
			tool.Tool{Name: "look", Run: func(context.Context, json.RawMessage) (string, error) { return "seen", nil }},
			tool.Tool{Name: "go_to_place", Class: tool.Moves, Run: func(context.Context, json.RawMessage) (string, error) { return "dispatched", nil }},
			tool.Tool{Name: "notify_operator", Run: func(_ context.Context, a json.RawMessage) (string, error) {
				var v struct{ Message string }
				_ = json.Unmarshal(a, &v)
				f.box.Notify(v.Message)
				return "operator notified", nil
			}},
		)
		say(t, f.box, "do the thing")
		f.OnTick(context.Background(), tick())
		if got := agentLines(t, f.box); f.llm.calls != tc.calls || len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: %d model calls, the agent said %q; want %d and one line %q", name, f.llm.calls, got, tc.calls, tc.want)
		}
	}
}

func TestSentWordsAMove(t *testing.T) {
	c := call{Name: "go_to_place", Args: `{"name":"H"}`,
		Result: "step 2 (preview_route): {\"reachable\":true,\"length_m\":30.9}\nstep 3 (dispatch_task): dispatched\n"}
	if got := unspoken([]call{c}); got != "Going to H (30.9 m)." {
		t.Errorf("unspoken = %q", got)
	}
	c.Result = "step 3 (dispatch_task): " + tool.DryRunResult
	if got := unspoken([]call{c}); got != "Dry run: would go to H; nothing was sent." {
		t.Errorf("dry run: unspoken = %q", got)
	}
	c.Result = "ERROR: skill go_to_place stopped at step 1/3 (find_place)"
	if got := unspoken([]call{c}); got != "go_to_place: "+c.Result {
		t.Errorf("a failed move must keep its error, got %q", got)
	}
	if got := unspoken([]call{{Name: "return_to_charge", Result: "step 4 (dispatch_task): dispatched"}}); got != "Going to the charger." {
		t.Errorf("charge: unspoken = %q", got)
	}
}

// A command that is exactly "go to <a place the map has>" or "go charge" runs
// its skill without the model; anything else, a question or an unknown place
// included, is the model's to decide.
func TestMoveFastPath(t *testing.T) {
	var active []string
	var standing []string
	run := func(texts ...string) (went []string, llmCalls int, said []string) {
		f := newFixture(t, llm.Message{Role: "assistant", Content: "IDLE"})
		f.ActiveTasks = func(context.Context) ([]string, error) { return active, nil }
		f.Standing = func() []string { return standing }
		_ = f.Tools.Add(
			tool.Tool{Name: "find_place", Run: func(_ context.Context, a json.RawMessage) (string, error) {
				var v struct{ Name string }
				if _ = json.Unmarshal(a, &v); v.Name != "A" && v.Name != "2F-lab" {
					return "", errors.New("no such place")
				}
				return `{"name":"` + v.Name + `"}`, nil
			}},
			tool.Tool{Name: "go_to_place", Class: tool.Moves, Run: func(_ context.Context, a json.RawMessage) (string, error) {
				var v struct{ Name string }
				_ = json.Unmarshal(a, &v)
				went = append(went, v.Name)
				return "step 3 (dispatch_task): dispatched", nil
			}},
			tool.Tool{Name: "return_to_charge", Class: tool.Moves, Run: func(context.Context, json.RawMessage) (string, error) {
				went = append(went, "charger")
				return "step 4 (dispatch_task): dispatched", nil
			}},
		)
		for _, text := range texts {
			say(t, f.box, text)
		}
		f.OnTick(context.Background(), tick())
		return went, f.llm.calls, agentLines(t, f.box)
	}
	for text, place := range map[string]string{
		"go to A": "A", " Go to A. ": "A", "please go back to A": "A", "go to 2F-lab": "2F-lab",
		"去 A 點": "A", "到 A 點去": "A", "回到 A 點": "A", "去A": "A",
		"go back to the charger": "charger", "回去充電": "charger",
	} {
		went, llmCalls, said := run(text)
		if llmCalls != 0 || len(went) != 1 || went[0] != place || len(said) != 1 || !strings.HasPrefix(said[0], "Going to ") {
			t.Errorf("%q: went %v after %d model calls, said %q; want %s and no model call", text, went, llmCalls, said, place)
		}
	}
	for _, text := range []string{
		"don't go to A", "go to A?", "can you go to A?", "go to A and then B", "go to the kitchen",
		"where is A?", "不要去 A 點", "去 A 點嗎？", "去廚房",
	} {
		if went, llmCalls, _ := run(text); llmCalls != 1 || len(went) != 0 {
			t.Errorf("%q: went %v after %d model calls; want the model to decide", text, went, llmCalls)
		}
	}
	// Two commands waiting: the later one may withdraw the first.
	if went, llmCalls, _ := run("go to A", "never mind"); llmCalls != 1 || len(went) != 0 {
		t.Errorf("two commands: went %v after %d model calls", went, llmCalls)
	}
	// A task is running: the model's call.
	active = []string{"robot01-goal-1"}
	for _, text := range []string{"go to A", "回去充電"} {
		if went, llmCalls, _ := run(text); llmCalls != 1 || len(went) != 0 {
			t.Errorf("%q with a task running: went %v after %d model calls", text, went, llmCalls)
		}
	}
	// A standing instruction does not stop the operator's own request: the
	// robot goes, and the answer lists what is on file.
	active, standing = nil, []string{"don't go to A"}
	for _, text := range []string{"go to A", "回去充電"} {
		went, llmCalls, said := run(text)
		if llmCalls != 0 || len(went) != 1 || len(said) != 1 || !strings.HasPrefix(said[0], "Going to ") || !strings.HasSuffix(said[0], "stay as they are: don't go to A") {
			t.Errorf("%q with a standing instruction: went %v after %d model calls, said %q", text, went, llmCalls, said)
		}
	}
}

// A reply the server cut at max_tokens is not shown and not acted on.
func TestCutReplyIsNotAnAnswer(t *testing.T) {
	cut := callMsg("cancel_task", `{"id":"robot01-goal-1"}`)
	cut.Content, cut.Cut = "Wait, let me re-read the observations. Hmm", true
	f := newFixture(t, cut)
	say(t, f.box, "what did I just ask you to do?")
	f.OnTick(context.Background(), tick())
	if got := agentLines(t, f.box); f.llm.calls != 1 || len(f.canceled) != 0 || len(got) != 1 || !strings.HasPrefix(got[0], "I could not settle") {
		t.Fatalf("%d model calls, canceled %v, said %q", f.llm.calls, f.canceled, got)
	}
}

// "Cancel that and go to B", one tool a round: the cancel must not end the turn.
func TestCancelThenGo(t *testing.T) {
	for text, rounds := range map[string]int{
		"cancel the current task and go to B": 0, // both halves in code
		"取消目前的任務，然後去 B":                       0,
		"cancel it, then bring the box to B":  1, // the second half is the model's
		"drop the patrol and go to B":         2, // all of it is
	} {
		replies := []llm.Message{callMsg("go_to_place", `{"name":"B"}`)}
		if rounds == 2 {
			replies = append([]llm.Message{callMsg("cancel_task", `{"id":"robot01-goal-1"}`)}, replies...)
		}
		f := newFixture(t, replies...)
		f.ActiveTasks = func(context.Context) ([]string, error) {
			if len(f.canceled) > 0 {
				return nil, nil
			}
			return []string{"robot01-goal-1"}, nil
		}
		went := 0
		_ = f.Tools.Add(tool.Tool{Name: "find_place", Run: func(context.Context, json.RawMessage) (string, error) { return "{}", nil }})
		_ = f.Tools.Add(tool.Tool{Name: "go_to_place", Class: tool.Moves, Run: func(context.Context, json.RawMessage) (string, error) {
			went++
			return "dispatched", nil
		}})
		say(t, f.box, text)
		f.OnTick(context.Background(), tick())
		got := agentLines(t, f.box)
		if f.llm.calls != rounds || len(f.canceled) != 1 || went != 1 || len(f.box.Pending()) != 0 || got[len(got)-1] != "Going to B." {
			t.Errorf("%q: llm calls %d, canceled %v, went %d times, said %q", text, f.llm.calls, f.canceled, went, got)
		}
		if rounds == 1 && !strings.Contains(f.llm.seen[0][1].Content, "dealt with just now, after the observations were taken: canceled") {
			t.Errorf("the model must be told of the cancel: %q", f.llm.seen[0][1].Content)
		}
	}
	for _, text := range []string{"cancel the current task", "don't stop, go to B", "stop by A and go to B", "hold on, where are you?", "取消了嗎，然後呢", "go to A and stop"} {
		if rest := afterCancel(text); rest != "" {
			t.Errorf("afterCancel(%q) = %q", text, rest)
		}
	}
}

// A stop is carried out in code whatever was sent after it, and the later
// command is still there for the next tick.
func TestStopIsNotLostToALaterMessage(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "IDLE"})
	say(t, f.box, "go to A")
	say(t, f.box, "stop")
	say(t, f.box, "what is the battery?")
	f.OnTick(context.Background(), tick())
	left := f.box.Pending()
	if f.llm.calls != 0 || len(f.canceled) != 1 || len(left) != 1 || left[0].Text != "what is the battery?" {
		t.Fatalf("llm calls=%d canceled=%v pending=%v", f.llm.calls, f.canceled, left)
	}
}

// A message that arrives while a stop runs does not interrupt it.
func TestStopIsNotPreempted(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "IDLE"})
	f.ActiveTasks = func(ctx context.Context) ([]string, error) { return []string{"robot01-goal-1"}, ctx.Err() }
	say(t, f.box, "stop")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.OnTick(ctx, tick())
	if len(f.canceled) != 1 {
		t.Fatalf("canceled %v, said %q", f.canceled, agentLines(t, f.box))
	}
}

// A move preempted before it was sent stays pending, and is not answered yet.
func TestPreemptedFastMoveStaysPending(t *testing.T) {
	f := newFixture(t, llm.Message{Content: "IDLE"})
	f.ActiveTasks = func(context.Context) ([]string, error) { return nil, nil }
	ctx, cancel := context.WithCancel(context.Background())
	_ = f.Tools.Add(
		tool.Tool{Name: "find_place", Run: func(context.Context, json.RawMessage) (string, error) { return "{}", nil }},
		tool.Tool{Name: "go_to_place", Class: tool.Moves, Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
			cancel()
			return "", ctx.Err()
		}},
	)
	say(t, f.box, "go to A")
	f.OnTick(ctx, tick())
	if got := agentLines(t, f.box); len(f.box.Pending()) != 1 || len(got) != 0 {
		t.Fatalf("pending=%d, said %q", len(f.box.Pending()), got)
	}
}

// Two commands waiting are dealt with one a turn, oldest first.
func TestTwoCommandsTakeATurnEach(t *testing.T) {
	f := newFixture(t, callMsg("go_to_place", `{"name":"A"}`), llm.Message{Role: "assistant", Content: "89%"})
	_ = f.Tools.Add(tool.Tool{Name: "go_to_place", Class: tool.Moves, Run: func(context.Context, json.RawMessage) (string, error) { return "dispatched", nil }})
	say(t, f.box, "go to A when you are ready")
	say(t, f.box, "what is the battery?")
	f.OnTick(context.Background(), tick())
	if left := f.box.Pending(); len(left) != 1 || left[0].Text != "what is the battery?" {
		t.Fatalf("pending after the first turn = %v", left)
	}
	f.OnTick(context.Background(), tick())
	if got := agentLines(t, f.box); len(f.box.Pending()) != 0 || len(got) != 2 || got[0] != "Going to A." || got[1] != "89%" {
		t.Fatalf("pending=%d, said %q", len(f.box.Pending()), got)
	}
}

// A command a later one withdraws is skipped, and the model's notes are not shown.
func TestWithdrawnCommandIsSkipped(t *testing.T) {
	f := newFixture(t, llm.Message{Role: "assistant", Content: "The second message withdraws the first.\n\nIDLE"})
	say(t, f.box, "go to A")
	say(t, f.box, "never mind")
	f.OnTick(context.Background(), tick())
	if got := agentLines(t, f.box); len(f.box.Pending()) != 1 || len(got) != 1 || got[0] != `Skipped "go to A": a later message changes it.` {
		t.Fatalf("pending=%d, said %q", len(f.box.Pending()), got)
	}
}

// The model is handed the command itself, quoted in its instruction, and told
// of the ones sent after it.
func TestInstructionQuotesTheCommand(t *testing.T) {
	f := newFixture(t, llm.Message{Role: "assistant", Content: "IDLE"})
	say(t, f.box, "where is the robot?")
	say(t, f.box, "機器人現在在哪裡？")
	f.OnTick(context.Background(), tick())
	user := f.llm.seen[0][1].Content
	if !strings.Contains(user, `just sent this message: "where is the robot?"`) || !strings.Contains(user, `also sent: "機器人現在在哪裡？"`) {
		t.Fatalf("instruction = %q", user)
	}
}

// What was said is the conversation's to remember. In the event log too, an
// old command stands in the prompt twice and is taken for a new one.
func TestWhatWasSaidStaysOutOfTheEventLog(t *testing.T) {
	f := newFixture(t, callMsg("notify_operator", `{"message":"The battery is at 89%."}`))
	_ = f.Tools.Add(tool.Tool{Name: "notify_operator", Run: func(context.Context, json.RawMessage) (string, error) {
		f.box.Notify("The battery is at 89%.")
		return "operator notified", nil
	}})
	say(t, f.box, "what is the battery level?")
	f.OnTick(context.Background(), tick())
	if got := f.Mem.Snapshot().Text; got != "" {
		t.Fatalf("event log = %q, want nothing: only the two sides spoke", got)
	}
	if got := f.box.History().Snapshot().Text; !strings.Contains(got, `operator: "what is the battery level?"`) || !strings.Contains(got, `you: "The battery is at 89%."`) {
		t.Fatalf("conversation = %q, want both lines", got)
	}

	// A real action is still an event.
	f = newFixture(t, callMsg("cancel_task", `{"id":"robot01-goal-1"}`))
	say(t, f.box, "cancel that task")
	f.OnTick(context.Background(), tick())
	if got := f.Mem.Snapshot().Text; !strings.Contains(got, "cancel_task") || strings.Contains(got, "cancel that task") {
		t.Fatalf("event log = %q, want the action without the operator's words", got)
	}
}
