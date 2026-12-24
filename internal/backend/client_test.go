package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The client logs in once, sends the token, and logs in again on a 401.
func TestLoginAndReloginOn401(t *testing.T) {
	logins, valid := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/login" {
			logins++
			valid = "tok" + string(rune('0'+logins))
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": valid})
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+valid {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(ActiveTasks{})
	}))
	defer srv.Close()

	c := NewClient(srv.URL, time.Second).WithLogin("admin", "pw")
	for range 2 {
		if _, err := c.GetActiveTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1 for two requests", logins)
	}
	valid = "expired-on-the-server"
	if _, err := c.GetActiveTasks(context.Background()); err != nil || logins != 2 {
		t.Fatalf("after expiry: err=%v logins=%d, want a silent re-login", err, logins)
	}
}

// A refusal's code and detail reach the caller: the model reads them.
func TestAPIErrorCarriesDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":"A task is running.","code":"task_running"}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, time.Second)

	_, err := c.PostTask(context.Background(), TaskRequest{ID: "x"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 409 || ae.Code != "task_running" || ae.Detail != "A task is running." {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.GetTaskState(context.Background(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("404 must be ErrNotFound, got %v", err)
	}
}
