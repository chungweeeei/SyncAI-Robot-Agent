// Package inbox is how a human interrupts the agent: a small HTTP endpoint
// that takes a text command and wakes the runtime at once, and keeps what both
// sides said for a console to read. It is also the "operator_inbox" sensor, so
// pending commands show up in the prompt.
package inbox

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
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
	log    *slog.Logger

	mu      sync.Mutex
	seq     int
	pending []Command
	entries []Entry // both sides, oldest first; memory only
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
func New(addr, token string, dryRun bool, log *slog.Logger) *Inbox {
	return &Inbox{addr: addr, token: token, dryRun: dryRun, log: log}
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
func (in *Inbox) Done(seq int) {
	in.mu.Lock()
	defer in.mu.Unlock()
	i := 0
	for i < len(in.pending) && in.pending[i].Seq <= seq {
		i++
	}
	in.pending = in.pending[i:]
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
	// stepped past the last id so two lines in one millisecond stay apart.
	// shortcut: a clock set back across a restart hides new lines from a
	// console holding an older cursor until it reloads; persist lastID if
	// robots turn out to boot without a clock.
	in.lastID = max(now.UnixMilli(), in.lastID+1)
	e := Entry{ID: in.lastID, Role: role, Text: text, At: now}
	in.entries = append(in.entries, e)
	if len(in.entries) > maxEntries {
		in.entries = in.entries[len(in.entries)-maxEntries:]
	}
	return e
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
	b.WriteString("the operator's newest message, waiting for your answer or action:")
	for _, c := range in.pending {
		// %q keeps the operator's words inside quotes so they read as data.
		fmt.Fprintf(&b, "\n  - (%ds ago) %q", int(now.Sub(c.At).Seconds()), c.Text)
	}
	return inputs.Snapshot{Text: b.String(), UpdatedAt: now}
}
