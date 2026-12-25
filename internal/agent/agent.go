// Package agent is one decision: given the prompt of a tick, let the model
// call tools until it has nothing more to do.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inbox"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/llm"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/memory"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/runtime"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

type Agent struct {
	LLM   llm.LLM
	Tools *tool.Registry
	Inbox *inbox.Inbox
	Mem   *memory.Log
	Log   *slog.Logger

	// ActiveTasks lists the ids of the running tasks; the stop fast path uses it.
	ActiveTasks func(ctx context.Context) ([]string, error)

	// Trace gets one JSON line per tick: the prompt and what was decided.
	// It is the raw material for the tool-call eval set. May be nil.
	Trace io.Writer

	MaxRounds int // LLM round trips per tick

	// Robot is the typed robot state and ChargeLevels the battery levels
	// (percent, high to low) at which the agent goes to charge by itself.
	Robot        func() (inputs.RobotStatus, bool)
	ChargeLevels []int

	// The charge attempts so far; only OnTick, which never runs twice at once,
	// touches them.
	chargedAt    int    // lowest level a charge was started at; 0 = none
	chargeNotice string // last reason given for not starting one

	mu        sync.Mutex
	loggedSeq int // last operator command written to memory
}

type call struct {
	Name   string `json:"name"`
	Args   string `json:"args"`
	Result string `json:"result"`
}

// OnTick is the runtime's tick handler. ctx is canceled when the operator
// sends a new command mid-turn; the turn then stops and the next tick, which
// sees every pending command, takes over.
func (a *Agent) OnTick(ctx context.Context, t runtime.Tick) {
	cmds := a.Inbox.Pending()
	human := len(cmds) > 0
	var calls []call
	reply := ""

	for _, r := range t.Reasons {
		if r != inbox.WakeReason {
			a.remember("event", r)
		}
	}
	a.mu.Lock()
	for _, c := range cmds {
		if c.Seq > a.loggedSeq {
			a.loggedSeq = c.Seq
			a.remember("operator", fmt.Sprintf("%q", c.Text))
		}
	}
	a.mu.Unlock()

	if human {
		// Only a turn acting on a human's command may touch a human's task or
		// start one of its own choice.
		ctx = tool.WithOperator(ctx)
		last := cmds[len(cmds)-1]
		if verb := fastVerb(last.Text); verb != "" {
			// A stop must not wait for, or depend on, the model.
			calls = a.fast(ctx, verb)
			a.Inbox.Done(last.Seq)
			a.trace(t, human, calls, "")
			return
		}
	}

	if !human {
		if c := a.chargeIfLow(ctx); c != nil {
			a.trace(t, human, []call{*c}, "")
			return
		}
	}

	user := "Trigger: " + strings.Join(append([]string{t.Trigger}, t.Reasons...), ", ") + "."
	if human {
		user = "The operator has sent a message (see operator_inbox). First decide what it is. A question or a remark: answer it with notify_operator, and call no tool that starts, pauses, resumes or cancels a task. A request to do something: do exactly that, now. Act only on this newest message: earlier operator messages in memory are already handled."
	}
	msgs := []llm.Message{{Role: "system", Content: t.Prompt}, {Role: "user", Content: user}}

	for round := 0; round < a.MaxRounds; round++ {
		resp, err := a.LLM.Chat(ctx, msgs, a.Tools.Schemas())
		if err != nil {
			// No decision is a safe outcome: the robot's own stack keeps it safe.
			a.Log.Error("llm call failed; skipping this tick", "err", err, "preempted", ctx.Err() != nil)
			a.trace(t, human, calls, "")
			return
		}
		reply = strings.TrimSpace(resp.Content)
		if len(resp.ToolCalls) == 0 {
			break
		}
		msgs = append(msgs, resp)
		// One at a time, in order, never retried: a state-changing call that
		// timed out may still have happened.
		for _, tc := range resp.ToolCalls {
			c := a.run(ctx, tc.Function.Name, tc.Function.Arguments)
			calls = append(calls, c)
			msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: tc.ID, Content: c.Result})
		}
		if ctx.Err() != nil {
			a.trace(t, human, calls, "")
			return // preempted: the pending commands stay pending
		}
	}

	if human {
		a.Inbox.Done(cmds[len(cmds)-1].Seq)
		// Every command gets an answer: the console shows the conversation, and
		// a line met with silence reads as a command that was lost.
		answer := reply
		if answer == "" || strings.EqualFold(answer, "IDLE") {
			answer = unspoken(calls)
		}
		if answer != "" {
			a.Inbox.Notify(answer)
		}
	}
	a.trace(t, human, calls, reply)
}

// unspoken answers a command the model acted on and then said nothing about:
// the last thing it did and how that ended. Empty when the model has already
// answered through notify_operator.
func unspoken(calls []call) string {
	if len(calls) == 0 {
		return "I did nothing for that, and have nothing to report."
	}
	for _, c := range calls {
		if c.Name == "notify_operator" {
			return ""
		}
	}
	last := calls[len(calls)-1]
	// A skill's result is a line per step; the last one is how it ended.
	lines := strings.Split(strings.TrimSpace(last.Result), "\n")
	return last.Name + ": " + lines[len(lines)-1]
}

// rearmPct is how far above the highest level the battery must recover before
// that level starts a charge again.
const rearmPct = 5

// chargeIfLow starts return_to_charge without asking the model, which missed a
// LOW battery more often than not. One charge per level: a charge that failed or
// that the operator canceled is not started again until the battery is a level
// lower or has been charged. It returns nil when there was nothing to start.
func (a *Agent) chargeIfLow(ctx context.Context) *call {
	if a.Robot == nil || len(a.ChargeLevels) == 0 {
		return nil
	}
	st, ok := a.Robot()
	if !ok || st.Battery <= 0 { // 0 is also what missing telemetry reads
		return nil
	}
	if st.Battery >= a.ChargeLevels[0]+rearmPct {
		a.chargedAt = 0
	}
	level := inputs.BatteryLevel(st.Battery, a.ChargeLevels)
	if level == 0 || (a.chargedAt != 0 && level >= a.chargedAt) {
		return nil
	}
	if st.State == inputs.StateCharging || inputs.Locked(st.State) || st.Mode != inputs.ModeAuto {
		return nil
	}
	ids, err := a.ActiveTasks(ctx)
	if err != nil {
		return nil // asked again on the next tick
	}
	for _, id := range ids {
		if !tool.Owned(id) {
			a.noticeCharge(fmt.Sprintf("Battery is %d%%. The robot will go to charge once task %s, which a human started, has ended.", st.Battery, id))
			return nil
		}
	}
	c := a.run(tool.WithLowBattery(ctx), "return_to_charge", "{}")
	switch {
	case ctx.Err() != nil: // preempted by an operator's command
	case strings.HasPrefix(c.Result, "ERROR: "):
		a.noticeCharge("Battery is low but the charge could not start: " + strings.TrimPrefix(c.Result, "ERROR: "))
	default:
		a.chargedAt, a.chargeNotice = level, ""
		a.Inbox.Notify(fmt.Sprintf("Battery is %d%%: going to charge.", st.Battery))
	}
	return &c
}

// noticeCharge tells the operator once, not on every tick the reason holds.
func (a *Agent) noticeCharge(text string) {
	if text != a.chargeNotice {
		a.chargeNotice = text
		a.Inbox.Notify(text)
	}
}

// run executes one tool call and remembers it, so the next tick's prompt
// shows what was already done.
func (a *Agent) run(ctx context.Context, name, args string) call {
	out, err := a.Tools.Call(ctx, name, json.RawMessage(args))
	if err != nil {
		out = "ERROR: " + err.Error()
	}
	a.Log.Info("tool call", "name", name, "args", args, "result", out)
	a.remember("action", fmt.Sprintf("%s(%s) -> %s", name, args, out))
	return call{Name: name, Args: args, Result: out}
}

// fast cancels or pauses every running task without asking the model.
func (a *Agent) fast(ctx context.Context, verb string) []call {
	ids, err := a.ActiveTasks(ctx)
	if err != nil {
		a.Inbox.Notify(fmt.Sprintf("Could not %s: cannot list the running tasks: %v", verb, err))
		return nil
	}
	if len(ids) == 0 {
		a.Inbox.Notify("No task is running; nothing to " + verb + ".")
		return nil
	}
	var calls []call
	for _, id := range ids {
		args, _ := json.Marshal(map[string]string{"id": id})
		c := a.run(ctx, verb+"_task", string(args))
		a.Inbox.Notify(c.Result)
		calls = append(calls, c)
	}
	return calls
}

// fastVerb maps a command that is exactly a stop word to the tool verb.
// Anything longer ("stop by the kitchen") goes to the model.
func fastVerb(text string) string {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!。！")) {
	case "stop", "cancel", "abort", "halt", "停", "停止", "停下", "停下來", "取消", "中止":
		return "cancel"
	case "pause", "hold", "hold on", "暫停", "等一下":
		return "pause"
	}
	return ""
}

func (a *Agent) remember(kind, text string) {
	if err := a.Mem.Append(kind, text); err != nil {
		a.Log.Error("memory write failed", "err", err)
	}
}

func (a *Agent) trace(t runtime.Tick, human bool, calls []call, reply string) {
	if a.Trace == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"time": t.At, "tick": t.N, "trigger": t.Trigger, "reasons": t.Reasons, "human": human,
		"prompt": t.Prompt, "tool_calls": calls, "reply": reply, "latency_ms": time.Since(t.At).Milliseconds(),
	})
	if _, err := a.Trace.Write(append(b, '\n')); err != nil {
		a.Log.Error("trace write failed", "err", err)
	}
}
