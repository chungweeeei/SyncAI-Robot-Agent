// Package inbox is how a human interrupts the agent: a small HTTP endpoint
// that takes a text command and wakes the runtime at once, and keeps what both
// sides said, for a console to read and for the model to remember. It is the
// "operator_inbox" sensor (the commands waiting) and, through History, the
// "conversation" one (what was said before them).
package inbox

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/memory"
)

// WakeReason is the reason a new command wakes the runtime with; the runtime
// preempts a running tick on it.
const WakeReason = "operator_inbox:command"

// Command is one thing the operator said.
type Command struct {
	ID   int64     `json:"id"` // its Entry's id in the conversation
	Seq  int       `json:"seq"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Message is something the agent told the operator.
type Message struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Entry is one line of the conversation, from either side.
type Entry struct {
	ID   int64     `json:"id"`
	Role string    `json:"role"` // RoleOperator or RoleAgent
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

const (
	RoleOperator = "operator"
	RoleAgent    = "agent"
)

// Conversation is what GET /conversation answers.
type Conversation struct {
	Entries []Entry `json:"entries"`
	// Busy: a command is still waiting for the agent.
	Busy bool `json:"busy"`
	// DryRun: the agent decides but does not act, so a console can say so.
	DryRun bool `json:"dry_run"`
}

type Inbox struct {
	addr   string
	token  string // when set, requests need "Authorization: Bearer <token>"
	dryRun bool
	path   string // the conversation's file; "" keeps it in memory only
	log    *slog.Logger

	mu      sync.Mutex
	seq     int
	pending []Command
	entries []Entry // both sides, oldest first: the newest maxEntries
	lastID  int64
	wake    inputs.WakeFunc
}

const (
	maxCommandBytes = 2000
	maxPending      = 20
	maxEntries      = 200
	maxMessages     = 50
)

// New makes an inbox listening on addr. Commands can move the robot, so bind
// to localhost unless a token is set. dryRun is only reported, never acted on.
// path is the file the conversation is kept in, so a restarted agent and its
// console still have it; "" keeps it in memory only. A command that was
// waiting when the agent stopped comes back as a line of the conversation,
// not as a command: it is not carried out after a restart.
// shortcut: reads the whole file for its tail and never rotates it (about 150
// bytes a line); rotate it once it is slow to read at start.
func New(addr, token string, dryRun bool, path string, log *slog.Logger) (*Inbox, error) {
	in := &Inbox{addr: addr, token: token, dryRun: dryRun, path: path, log: log}
	if path == "" {
		return in, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.ID > in.lastID { // a torn last line is skipped, not fatal
			in.keep(e)
		}
	}
	return in, sc.Err()
}

func (in *Inbox) Name() string { return "operator_inbox" }

// Run serves HTTP until ctx is canceled.
func (in *Inbox) Run(ctx context.Context, wake inputs.WakeFunc) error {
	in.mu.Lock()
	in.wake = wake
	in.mu.Unlock()

	ln, err := net.Listen("tcp", in.addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: in.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	in.log.Info("operator inbox listening", "addr", ln.Addr().String())
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return ctx.Err()
}

// Handler serves POST /command {"text": "..."}, GET /conversation?after=<id>
// and GET /messages.
func (in *Inbox) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /command", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2*maxCommandBytes)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `body must be JSON: {"text": "..."}`, http.StatusBadRequest)
			return
		}
		text := strings.TrimSpace(body.Text)
		if text == "" || len(text) > maxCommandBytes {
			http.Error(w, fmt.Sprintf("text must be 1 to %d bytes", maxCommandBytes), http.StatusBadRequest)
			return
		}
		cmd, ok := in.add(text)
		if !ok {
			http.Error(w, "too many commands are waiting", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(cmd)
	})
	mux.HandleFunc("GET /conversation", func(w http.ResponseWriter, r *http.Request) {
		var after int64
		if s := r.URL.Query().Get("after"); s != "" {
			var err error
			if after, err = strconv.ParseInt(s, 10, 64); err != nil {
				http.Error(w, "after must be an entry id", http.StatusBadRequest)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(in.conversation(after))
	})
	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, _ *http.Request) {
		out := []Message{}
		in.mu.Lock()
		for _, e := range in.entries {
			if e.Role == RoleAgent {
				out = append(out, Message{Text: e.Text, At: e.At})
			}
		}
		in.mu.Unlock()
		if len(out) > maxMessages {
			out = out[len(out)-maxMessages:]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if in.token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(in.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (in *Inbox) add(text string) (Command, bool) {
	in.mu.Lock()
	if len(in.pending) >= maxPending {
		in.mu.Unlock()
		return Command{}, false
	}
	in.seq++
	e := in.say(RoleOperator, text)
	cmd := Command{ID: e.ID, Seq: in.seq, Text: text, At: e.At}
	in.pending = append(in.pending, cmd)
	wake := in.wake
	in.mu.Unlock()
	if wake != nil {
		wake(WakeReason)
	}
	return cmd, true
}

// Pending returns the commands not handled yet, oldest first.
func (in *Inbox) Pending() []Command {
	in.mu.Lock()
	defer in.mu.Unlock()
	return append([]Command{}, in.pending...)
}

// Done marks every command up to seq as handled. A turn that was preempted
// does not call it, so its commands are still pending for the next turn.
// Commands left over wake the runtime: their own wake may be spent already.
func (in *Inbox) Done(seq int) {
	in.mu.Lock()
	i := 0
	for i < len(in.pending) && in.pending[i].Seq <= seq {
		i++
	}
	in.pending = in.pending[i:]
	wake, left := in.wake, len(in.pending) > 0
	in.mu.Unlock()
	if left && wake != nil {
		wake(WakeReason)
	}
}

// Notify keeps a message for the operator (GET /conversation, GET /messages)
// and logs it.
func (in *Inbox) Notify(text string) {
	in.log.Warn("notify operator", "message", text)
	in.mu.Lock()
	defer in.mu.Unlock()
	in.say(RoleAgent, text)
}

// say adds one line to the conversation. The caller holds in.mu.
func (in *Inbox) say(role, text string) Entry {
	// To the millisecond: "at" is then three digits of a second at most, the
	// one form every browser's Date parses.
	now := time.Now().Truncate(time.Millisecond)
	// Unix ms, so a console's cursor stays behind new lines across a restart;
	// stepped past the last id, which the file carries over a restart, so two
	// lines in one millisecond or a clock set back still sort after it.
	e := Entry{ID: max(now.UnixMilli(), in.lastID+1), Role: role, Text: text, At: now}
	in.keep(e)
	if in.path != "" {
		// A failed write is logged and the line still kept: losing the file
		// must not lose the answer.
		if err := appendLine(in.path, e); err != nil {
			in.log.Error("conversation write failed", "err", err)
		}
	}
	return e
}

// keep adds a line and drops the oldest past maxEntries. The caller holds in.mu.
func (in *Inbox) keep(e Entry) {
	in.lastID = e.ID
	in.entries = append(in.entries, e)
	if len(in.entries) > maxEntries {
		in.entries = in.entries[len(in.entries)-maxEntries:]
	}
}

func appendLine(path string, e Entry) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	_, err = f.Write(append(b, '\n'))
	return err
}

// conversation is every line after the given id, with the agent's state.
func (in *Inbox) conversation(after int64) Conversation {
	in.mu.Lock()
	defer in.mu.Unlock()
	c := Conversation{Entries: []Entry{}, Busy: len(in.pending) > 0, DryRun: in.dryRun}
	for _, e := range in.entries {
		if e.ID > after {
			c.Entries = append(c.Entries, e)
		}
	}
	return c
}

func (in *Inbox) Snapshot() inputs.Snapshot {
	in.mu.Lock()
	defer in.mu.Unlock()
	if len(in.pending) == 0 {
		return inputs.Snapshot{}
	}
	now := time.Now()
	var b strings.Builder
	if len(in.pending) == 1 {
		b.WriteString("the operator's newest message, waiting for your answer or action:")
	} else {
		b.WriteString("the operator's newest messages, oldest first, waiting to be dealt with one at a time:")
	}
	for _, c := range in.pending {
		// %q keeps the operator's words inside quotes so they read as data.
		fmt.Fprintf(&b, "\n  - (%ds ago) %q", int(now.Sub(c.At).Seconds()), c.Text)
	}
	return inputs.Snapshot{Text: b.String(), UpdatedAt: now}
}

// What the model is shown of the conversation. Every model call reads it
// again, so it is bounded twice: a reply's wait grows with it.
const (
	historyLines = 12   // about six exchanges
	historyRunes = 1500 // of those lines together
	historyLine  = 200  // of one line
)

// History is the "conversation" sensor: what both sides said before the
// commands that are waiting now, so the model can tell what "there" or
// "again" means and what it has told the operator already.
func (in *Inbox) History() inputs.Sensor { return history{in} }

type history struct{ in *Inbox }

func (history) Name() string { return "conversation" }

func (history) Run(ctx context.Context, _ inputs.WakeFunc) error {
	<-ctx.Done()
	return ctx.Err()
}

func (h history) Snapshot() inputs.Snapshot {
	in := h.in
	in.mu.Lock()
	defer in.mu.Unlock()
	waiting := map[int64]bool{}
	for _, c := range in.pending {
		waiting[c.ID] = true
	}
	now := time.Now()
	var lines []string
	left := historyRunes
	for i := len(in.entries) - 1; i >= 0 && len(lines) < historyLines; i-- {
		e := in.entries[i]
		if waiting[e.ID] {
			continue
		}
		text := memory.Clip(e.Text, historyLine)
		if left -= utf8.RuneCountInString(text); left < 0 {
			break
		}
		who := "you"
		if e.Role == RoleOperator {
			who = "operator"
		}
		// %q keeps the words inside quotes so they read as data.
		lines = append(lines, fmt.Sprintf("\n  - %s ago %s: %q", memory.Age(now.Sub(e.At)), who, text))
	}
	if len(lines) == 0 {
		return inputs.Snapshot{}
	}
	slices.Reverse(lines)
	return inputs.Snapshot{
		Text:      "what was said before, oldest first (already handled: never carry one of these out again):" + strings.Join(lines, ""),
		UpdatedAt: now,
	}
}
