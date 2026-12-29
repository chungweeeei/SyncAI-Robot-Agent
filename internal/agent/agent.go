// Package agent is one decision: given the prompt of a tick, let the model
// call tools until it has nothing more to do.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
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

	// ActiveTasks lists the ids of the running tasks; the fast paths use it.
	ActiveTasks func(ctx context.Context) ([]string, error)
	// Standing is the operator's standing instructions, oldest first.
	Standing func() []string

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
	var cur inbox.Command // the one this turn deals with
	var calls []call
	reply := ""
	settled := false

	for _, r := range t.Reasons {
		if r != inbox.WakeReason {
			a.remember("event", r)
		}
	}
	if human {
		// Only a turn acting on a human's command may touch a human's task or
		// start one of its own choice.
		ctx = tool.WithOperator(ctx)
		// A stop must not wait for, or depend on, the model, whatever was sent
		// after it. Not cancelable: a message that arrives while it runs must
		// not undo it. The commands after it get a tick of their own.
		for _, c := range cmds {
			if verb := fastVerb(c.Text); verb != "" {
				calls = a.fast(context.WithoutCancel(ctx), verb)
				a.Inbox.Done(c.Seq)
				a.trace(t, human, calls, "")
				return
			}
		}
		// One command a turn, oldest first; Done wakes the next turn for the
		// rest. Given two at once the model answered both and carried out one.
		cur = cmds[0]
		// "cancel that and go to B": the cancel is as urgent as one by itself.
		if rest := afterCancel(cur.Text); rest != "" {
			calls = a.fast(context.WithoutCancel(ctx), "cancel")
			cur.Text = rest
		}
		// Not with a later one waiting: it may change or withdraw this one.
		if len(cmds) == 1 {
			if c := a.fastMove(ctx, cur.Text); c != nil {
				if ctx.Err() != nil && strings.HasPrefix(c.Result, "ERROR: ") {
					a.trace(t, human, append(calls, *c), "")
					return // preempted: the command stays pending
				}
				a.Inbox.Notify(unspoken([]call{*c}) + a.overrode([]call{*c}))
				a.Inbox.Done(cur.Seq)
				a.trace(t, human, append(calls, *c), "")
				return
			}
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
		// The message is quoted here, not only listed in operator_inbox: the
		// model has taken an earlier operator line for the newest one and
		// carried that out a second time. The last sentence keeps the two
		// sources apart: told only to answer from the conversation, it said
		// the robot was heading to a place an old line named; told nothing,
		// it did not look there for the operator's name.
		// In the sentence that decides, not as a rule after it or only above
		// the instructions' list: there the model still refused every second
		// request a standing instruction spoke against.
		outranks := ""
		if len(a.Standing()) > 0 {
			outranks = ", even where a standing instruction says otherwise: never refuse it for one, and take 'can you go to X?' as a request to go"
		}
		user = fmt.Sprintf("The operator has just sent this message: %q. First decide what it is. A question or a remark: answer it with notify_operator, and call no tool that starts, pauses, resumes or cancels a task. A request to do something: do exactly that, now%s. Act only on this message. The conversation in the observations is earlier and already handled: read it to understand what this message refers to (a name, a place, 'there', 'again'), and never carry out one of its lines by itself. If the message asks what was said earlier (the operator's name, what you told them), the answer is in the conversation; what the robot is doing now is in robot_state and task_status, never in the conversation.", cur.Text, outranks)
		// The observations are from before the cancel and still show the task.
		if len(calls) > 0 {
			user += " The operator also asked to cancel the running task first. That has been dealt with just now, after the observations were taken: " + calls[len(calls)-1].Result + "."
		}
		if len(cmds) > 1 {
			var later []string
			for _, c := range cmds[1:] {
				later = append(later, fmt.Sprintf("%q", c.Text))
			}
			user += " After it the operator also sent: " + strings.Join(later, ", ") + ". You will be given each of those by itself next, so do not answer it or carry it out now. But if one of them changes or withdraws the message above, do not carry that out: call no tool and reply with the single word IDLE."
		}
	}
	ran := len(calls) // by code, before the model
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
		if resp.Cut {
			// The model talked itself past max_tokens: half a thought is not an answer.
			reply = "I could not settle on an answer to that. Please say it another way."
			break
		}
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
			settled = settled || a.settles(c)
		}
		if ctx.Err() != nil {
			a.trace(t, human, calls, "")
			return // preempted: the pending commands stay pending
		}
		if human && settled {
			break // the command is answered or carried out: asking again only costs seconds
		}
	}

	if human {
		a.Inbox.Done(cur.Seq)
		// Every command gets an answer: the console shows the conversation, and
		// a line met with silence reads as a command that was lost.
		answer := reply
		// A settled turn's text came with its tool call: the model's notes, not an answer.
		if settled || answer == "" || strings.EqualFold(answer, "IDLE") {
			answer = unspoken(calls[ran:])
		}
		// The IDLE it was told to skip a command with; notes may come before it.
		if len(cmds) > 1 && len(calls) == ran && strings.HasSuffix(reply, "IDLE") {
			answer = fmt.Sprintf("Skipped %q: a later message changes it.", cur.Text)
		}
		if answer = strings.TrimSpace(answer + a.overrode(calls)); answer != "" {
			a.Inbox.Notify(answer)
		}
	}
	a.trace(t, human, calls, reply)
}

// settles reports whether a call ends an operator's turn: the operator has been
// answered, or the robot was sent off. A refused or failed call does not, so
// the model can still say why; nor does a cancel or a pause, which may be only
// the first half of "cancel that and go to B".
func (a *Agent) settles(c call) bool {
	if strings.HasPrefix(c.Result, "ERROR: ") {
		return false
	}
	t, ok := a.Tools.Get(c.Name)
	return c.Name == "notify_operator" || (ok && t.Class == tool.Moves)
}

// overrode is added to the answer when an operator's request moved the robot
// while standing instructions exist. The request wins, in code: whether the
// model keeps a remark as an instruction is its own choice, and the robot must
// not go or stay on that. The instructions are listed because the one who asks
// may not be the one who gave them; "" when there is nothing to say.
func (a *Agent) overrode(calls []call) string {
	notes := a.Standing()
	if len(notes) == 0 {
		return ""
	}
	for _, c := range calls {
		if t, ok := a.Tools.Get(c.Name); ok && t.Class == tool.Moves && !strings.HasPrefix(c.Result, "ERROR: ") {
			return " Your request comes before the standing instructions, which stay as they are: " + memory.Clip(strings.Join(notes, "; "), 300)
		}
	}
	return ""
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
	if s := sent(last); s != "" {
		return s
	}
	// A skill's result is a line per step; the last one is how it ended.
	lines := strings.Split(strings.TrimSpace(last.Result), "\n")
	return last.Name + ": " + lines[len(lines)-1]
}

var routeRe = regexp.MustCompile(`"length_m":([0-9.]+)`)

// sent words a skill that sent the robot somewhere; "" for any other call.
func sent(c call) string {
	var to string
	switch c.Name {
	case "go_to_place":
		var args struct{ Name string }
		_ = json.Unmarshal([]byte(c.Args), &args)
		to = args.Name
	case "return_to_charge":
		to = "the charger"
	}
	if to == "" || strings.HasPrefix(c.Result, "ERROR: ") {
		return ""
	}
	if m := routeRe.FindStringSubmatch(c.Result); m != nil {
		to += " (" + m[1] + " m)"
	}
	if strings.Contains(c.Result, tool.DryRunResult) {
		return "Dry run: would go to " + to + "; nothing was sent."
	}
	return "Going to " + to + "."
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
	// What it told the operator is in the conversation; said twice in the
	// prompt, an old line is taken for a new one.
	if name != "notify_operator" {
		a.remember("action", fmt.Sprintf("%s(%s) -> %s", name, args, out))
	}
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

// stopRes match a command that is only a stop or a pause, in a word or as a
// sentence ("please cancel the current task", "請取消目前的任務"): asking the
// model takes 6 to 11 s, and the robot walks on meanwhile. Anchored at both
// ends: "don't cancel it", "取消了嗎？" and "stop by the kitchen" go to the
// model. For "cancel that and go to B" see afterCancel.
var stopRes = func() (res []struct {
	verb string
	re   *regexp.Regexp
}) {
	for _, v := range []struct{ verb, en, zh string }{
		{"pause", `pause|hold on|hold`, `暫停|停一下|等一下`},
		{"cancel", `stop|cancel|abort|halt`, `停下來|停下|停止|停|取消|中止|終止`},
	} {
		for _, form := range []string{
			`(?i)^(?:(?:please|(?:can|could|would) you|now)[ ,]+)*(?:` + v.en + `)` +
				`(?: (?:it|that|this|moving|walking|the robot|(?:(?:all|the|this|that|your|my|current|running|active) )*(?:tasks?|missions?)))?` +
				`(?:,? (?:please|now|right now|immediately))*$`,
			`^(?:請|麻煩|幫我|先|立刻|立即|馬上|現在|[讓叫]?機器人)*(?:` + v.zh + `)掉?一?下?` +
				`(?:這個|那個|目前|現在|當前|正在|執行中?|進行中?|所有|全部|的)*(?:任務|機器人|移動|前進)?吧?$`,
			`^(?:請|麻煩|幫我|先|立刻|立即|馬上|現在)*[把將](?:這個|那個|目前|現在|當前|正在|執行中?|進行中?|所有|全部|的)*(?:任務|機器人)(?:` + v.zh + `)掉?吧?$`,
		} {
			res = append(res, struct {
				verb string
				re   *regexp.Regexp
			}{v.verb, regexp.MustCompile(form)})
		}
	}
	return res
}()

// fastVerb maps a command that is only a stop or a pause to the tool verb, ""
// for anything else.
func fastVerb(text string) string {
	text = strings.Trim(strings.TrimSpace(text), ".!。！")
	// "can you stop?" is a request; "stop?" and "取消？" are left to the model.
	if l := strings.ToLower(text); strings.HasPrefix(l, "can you ") || strings.HasPrefix(l, "could you ") || strings.HasPrefix(l, "would you ") {
		text = strings.TrimRight(text, "?？")
	}
	for _, s := range stopRes {
		if s.re.MatchString(text) {
			return s.verb
		}
	}
	return ""
}

var andThen = regexp.MustCompile(`(?i),? and then |,? and |,? then |, |\s*[，、,]?\s*(?:然後|接著|並且|再)\s*|[，,]`)

// afterCancel is what is left of a command that starts with a whole cancel
// ("cancel the current task and go to B" -> "go to B"), "" for any other. Not
// for a pause: "hold on, where are you?" does not ask for one.
func afterCancel(text string) string {
	at := andThen.FindStringIndex(text)
	if at == nil || fastVerb(text[:at[0]]) != "cancel" {
		return ""
	}
	return strings.TrimSpace(text[at[1]:])
}

// moveRes capture the place of a command that is exactly "go to <place>".
// Anchored at both ends: "don't go to A" and "go to A?" go to the model.
var moveRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^(?:please )?(?:go|move|walk|head)(?: back)? to (?:place |point )?(.+)$`),
	regexp.MustCompile(`^請?(?:回到|前往|去|到)\s*(.+?)\s*點?去?$`),
}

// fastMove runs go_to_place or return_to_charge for a command that is exactly
// that and nothing else, without asking the model; nil when the model must
// decide. The skill is guarded like the model's own call. A place the map does
// not have also goes to the model, which tells the operator what exists.
func (a *Agent) fastMove(ctx context.Context, text string) *call {
	text = strings.Trim(strings.TrimSpace(text), ".!。！")
	skill, args := "", "{}"
	switch strings.ToLower(text) {
	case "go charge", "go to the charger", "go back to the charger", "return to the charger", "去充電", "回去充電":
		skill = "return_to_charge"
	default:
		for _, re := range moveRes {
			if m := re.FindStringSubmatch(text); m != nil {
				b, _ := json.Marshal(map[string]string{"name": m[1]})
				if _, err := a.Tools.Call(ctx, "find_place", b); err == nil {
					skill, args = "go_to_place", string(b)
				}
				break
			}
		}
	}
	// A task already running may have to end first: that is a judgement. A
	// standing instruction is not one: the operator's own request outranks it.
	if skill == "" {
		return nil
	}
	if ids, err := a.ActiveTasks(ctx); err != nil || len(ids) > 0 {
		return nil
	}
	c := a.run(ctx, skill, args)
	return &c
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
