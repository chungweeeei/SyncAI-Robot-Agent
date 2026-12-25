package inbox

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
	in := New("", "", false, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	in := New("", "s3cret", false, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	in := New("", "", false, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	in := New("", "", true, slog.New(slog.NewTextHandler(io.Discard, nil)))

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
	in := New("", "", false, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
