package inbox

import (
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
	in := New("", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	in := New("", "s3cret", slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	in := New("", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	for range maxPending {
		post(in, `{"text":"x"}`, "")
	}
	if got := post(in, `{"text":"x"}`, ""); got != http.StatusTooManyRequests {
		t.Fatalf("over the limit = %d", got)
	}
}
