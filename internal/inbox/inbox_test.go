package inbox

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// open makes an inbox on the conversation file at path; "" keeps it in memory.
func open(t *testing.T, path, token string, dryRun bool) *Inbox {
	t.Helper()
	in, err := New("", token, dryRun, path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func post(in *Inbox, body, token string) int {
	req := httptest.NewRequest(http.MethodPost, "/command", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	in.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestCommandFlow(t *testing.T) {
	in := open(t, "", "", false)
	var woke []string
	in.wake = func(r string) { woke = append(woke, r) }

	for body, want := range map[string]int{
		`{"text":"go to the door"}`: http.StatusAccepted,
		`{"text":"   "}`:            http.StatusBadRequest,
		`not json`:                  http.StatusBadRequest,
		`{"text":"` + strings.Repeat("x", 3000) + `"}`: http.StatusBadRequest,
	} {
		if got := post(in, body, ""); got != want {
			t.Errorf("POST %.30s = %d, want %d", body, got, want)
		}
	}
	if len(woke) != 1 || woke[0] != WakeReason {
		t.Fatalf("woke = %v, want one wake for the one accepted command", woke)
	}
	post(in, `{"text":"then sit"}`, "")

	p := in.Pending()
	if len(p) != 2 || p[0].Text != "go to the door" || !strings.Contains(in.Snapshot().Text, `"then sit"`) {
		t.Fatalf("pending = %+v, snapshot = %q", p, in.Snapshot().Text)
	}
	in.Done(p[0].Seq)
	if p = in.Pending(); len(p) != 1 || p[0].Text != "then sit" {
		t.Fatalf("after Done: %+v", p)
	}
	in.Done(p[0].Seq)
	if in.Snapshot().Text != "" {
		t.Fatal("an empty inbox must add nothing to the prompt")
	}
}

func TestTokenRequired(t *testing.T) {
	in := open(t, "", "s3cret", false)
	if got := post(in, `{"text":"stop"}`, ""); got != http.StatusUnauthorized {
		t.Fatalf("no token = %d", got)
	}
	if got := post(in, `{"text":"stop"}`, "wrong"); got != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", got)
	}
	if got := post(in, `{"text":"stop"}`, "s3cret"); got != http.StatusAccepted {
		t.Fatalf("right token = %d", got)
	}
}

func TestPendingIsBounded(t *testing.T) {
	in := open(t, "", "", false)
	for range maxPending {
		post(in, `{"text":"x"}`, "")
	}
	if got := post(in, `{"text":"x"}`, ""); got != http.StatusTooManyRequests {
		t.Fatalf("over the limit = %d", got)
	}
}

func get(t *testing.T, in *Inbox, path string, into any) {
	t.Helper()
	rec := httptest.NewRecorder()
	in.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		t.Fatalf("GET %s: %v in %s", path, err, rec.Body)
	}
}

func TestConversation(t *testing.T) {
	in := open(t, "", "", true)

	var c Conversation
	get(t, in, "/conversation", &c)
	if c.Entries == nil || len(c.Entries) != 0 || c.Busy || !c.DryRun {
		t.Fatalf("empty = %+v, want no entries (not null), idle, dry run", c)
	}

	// Three lines well inside one millisecond: the ids must still step.
	post(in, `{"text":"go to the door"}`, "")
	in.Notify("On my way.")
	in.Notify("Arrived.")
	get(t, in, "/conversation", &c)
	if len(c.Entries) != 3 || !c.Busy {
		t.Fatalf("after one command and two replies = %+v", c)
	}
	for i, want := range []Entry{{Role: RoleOperator, Text: "go to the door"}, {Role: RoleAgent, Text: "On my way."}, {Role: RoleAgent, Text: "Arrived."}} {
		got := c.Entries[i]
		if got.Role != want.Role || got.Text != want.Text || (i > 0 && got.ID <= c.Entries[i-1].ID) {
			t.Fatalf("entry %d = %+v, want %s %q with a larger id than the one before", i, got, want.Role, want.Text)
		}
	}
	if cmd := in.Pending()[0]; cmd.ID != c.Entries[0].ID {
		t.Fatalf("command id %d, its entry's %d", cmd.ID, c.Entries[0].ID)
	}

	var rest Conversation
	get(t, in, fmt.Sprintf("/conversation?after=%d", c.Entries[0].ID), &rest)
	if len(rest.Entries) != 2 || rest.Entries[0].Text != "On my way." {
		t.Fatalf("after the first id = %+v, want the two replies", rest.Entries)
	}

	in.Done(in.Pending()[0].Seq)
	get(t, in, fmt.Sprintf("/conversation?after=%d", c.Entries[2].ID), &rest)
	if len(rest.Entries) != 0 || rest.Busy {
		t.Fatalf("handled and read to the end = %+v, want nothing new and idle", rest)
	}

	// /messages keeps its shape for curl: the agent's lines only, no id.
	var msgs []map[string]any
	get(t, in, "/messages", &msgs)
	if len(msgs) != 2 || msgs[0]["text"] != "On my way." || len(msgs[0]) != 2 {
		t.Fatalf("messages = %v, want the two replies as {text, at}", msgs)
	}

	rec := httptest.NewRecorder()
	in.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/conversation?after=abc", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("after=abc = %d, want 400", rec.Code)
	}
}

func TestConversationIsBounded(t *testing.T) {
	in := open(t, "", "", false)
	for i := range maxEntries + 10 {
		in.Notify(fmt.Sprint(i))
	}
	var c Conversation
	get(t, in, "/conversation", &c)
	if len(c.Entries) != maxEntries || c.Entries[0].Text != "10" {
		t.Fatalf("%d entries from %q, want the newest %d", len(c.Entries), c.Entries[0].Text, maxEntries)
	}
	var msgs []Message
	get(t, in, "/messages", &msgs)
	if len(msgs) != maxMessages || msgs[maxMessages-1].Text != fmt.Sprint(maxEntries+9) {
		t.Fatalf("%d messages ending %q, want the newest %d", len(msgs), msgs[len(msgs)-1].Text, maxMessages)
	}
}

// A restarted agent, and the console reading it, still have the conversation.
func TestConversationSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "conversation.jsonl")
	in := open(t, path, "", false)
	post(in, `{"text":"go to the door"}`, "")
	in.Notify("On my way.")
	var before Conversation
	get(t, in, "/conversation", &before)

	// A torn last line (power cut mid-write) must not stop the agent from starting.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(`{"id":17`)
	f.Close()

	in = open(t, path, "", false)
	var after Conversation
	get(t, in, "/conversation", &after)
	if len(after.Entries) != 2 || after.Entries[0] != before.Entries[0] || after.Entries[1] != before.Entries[1] {
		t.Fatalf("after a restart = %+v, want %+v", after.Entries, before.Entries)
	}
	// The command that was waiting is a line of the conversation now, not a
	// command: nothing is carried out because the agent came back.
	if len(in.Pending()) != 0 || after.Busy || !strings.Contains(in.History().Snapshot().Text, `operator: "go to the door"`) {
		t.Fatalf("pending %v, busy %v, history %q", in.Pending(), after.Busy, in.History().Snapshot().Text)
	}
	// A console's cursor stays behind what is said next.
	in.Notify("Arrived.")
	get(t, in, fmt.Sprintf("/conversation?after=%d", before.Entries[1].ID), &after)
	if len(after.Entries) != 1 || after.Entries[0].Text != "Arrived." {
		t.Fatalf("after the old cursor = %+v, want the one new line", after.Entries)
	}

	for i := range maxEntries + 5 {
		in.Notify(fmt.Sprint(i))
	}
	in = open(t, path, "", false)
	get(t, in, "/conversation", &after)
	if len(after.Entries) != maxEntries || after.Entries[maxEntries-1].Text != fmt.Sprint(maxEntries+4) {
		t.Fatalf("%d entries loaded, want the newest %d", len(after.Entries), maxEntries)
	}
}

// The model is shown what was said before the waiting command, and no more
// than a bounded tail of it.
func TestHistory(t *testing.T) {
	in := open(t, "", "", false)
	text := func() string { return in.History().Snapshot().Text }
	if text() != "" {
		t.Fatalf("no conversation yet, got %q", text())
	}
	post(in, `{"text":"where is A?"}`, "")
	if text() != "" {
		t.Fatalf("a waiting command is not history, got %q", text())
	}
	in.Notify("A is at (6.4, 31.9).")
	in.Done(in.Pending()[0].Seq)
	post(in, `{"text":"go there"}`, "")
	got := text()
	op, you := strings.Index(got, `operator: "where is A?"`), strings.Index(got, `you: "A is at (6.4, 31.9)."`)
	if op < 0 || you < op || strings.Contains(got, "go there") {
		t.Fatalf("want the handled exchange, oldest first, without the waiting command; got %q", got)
	}

	in = open(t, "", "", false)
	for i := range historyLines + 8 {
		in.Notify(fmt.Sprintf("line %d", i))
	}
	got = text()
	if n := strings.Count(got, "\n"); n != historyLines || strings.Contains(got, `"line 7"`) || !strings.HasSuffix(got, fmt.Sprintf(`"line %d"`, historyLines+7)) {
		t.Fatalf("%d lines, want the newest %d: %q", n, historyLines, got)
	}

	in = open(t, "", "", false)
	for range historyLines {
		in.Notify(strings.Repeat("長", 900))
	}
	got = text()
	if n := strings.Count(got, "\n"); n != historyRunes/(historyLine+1) || strings.Contains(got, strings.Repeat("長", historyLine+1)) {
		t.Fatalf("%d lines of %d runes at most, want %d: the lines together are bounded too", n, historyLine, historyRunes/(historyLine+1))
	}
}

// A command left behind by Done gets a wake of its own, or it would wait for
// the slow timer.
func TestDoneWakesForWhatIsLeft(t *testing.T) {
	in, _ := New("", "", false, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	wakes := 0
	in.wake = func(string) { wakes++ }
	first, _ := in.add("stop")
	second, _ := in.add("what is the battery?")
	wakes = 0
	if in.Done(first.Seq); wakes != 1 {
		t.Fatalf("%d wakes with a command left, want 1", wakes)
	}
	if in.Done(second.Seq); wakes != 1 {
		t.Fatalf("%d wakes with none left, want no more", wakes)
	}
}
