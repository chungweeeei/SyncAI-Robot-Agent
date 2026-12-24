package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrNotFound means the backend returned 404.
// For /api/v1/robot/state, it means the robot_state node has never published, or the backend just restarted and its cache is empty.
var ErrNotFound = errors.New("backend: not found")

// APIError is a non-2xx response from the backend. Detail / Code come from the body's {"detail", "code"},
// e.g. 409 task_running, 409 error_latched; this text is passed back to the LLM as is.
type APIError struct {
	Method, Path string
	Status       int
	Code, Detail string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// Is makes errors.Is(err, ErrNotFound) true for 404.
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// Client calls the backend's REST API. It is safe for concurrent use by multiple goroutines.
type Client struct {
	baseURL string
	http    *http.Client

	user, pass string // empty user means no login (tests, or a backend without auth)
	mu         sync.Mutex
	token      string
}

// NewClient creates a client. baseURL is e.g. "http://localhost:3000";
// timeout is the limit for a single request and should be shorter than the sensor's poll interval.
func NewClient(baseURL string, timeout time.Duration) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http: &http.Client{
			Timeout: timeout,
		},
	}
}

// WithLogin sets the login account; it logs in for a Bearer token on the first request and again on every 401.
func (c *Client) WithLogin(user, pass string) *Client {
	c.user, c.pass = user, pass
	return c
}

// getJSON sends a GET request and decodes a 200 response into out.
func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// do sends a request; if in is not nil it is the JSON body, and if out is not nil the 2xx response is decoded into it.
// On 401 it logs in again and resends once (the backend has not accepted the request yet, so resending is safe).
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	err := c.once(ctx, method, path, in, out)
	var ae *APIError
	if c.user != "" && errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		c.mu.Lock()
		c.token = ""
		c.mu.Unlock()
		err = c.once(ctx, method, path, in, out)
	}
	return err
}

func (c *Client) once(ctx context.Context, method, path string, in, out any) error {
	token, err := c.bearer(ctx)
	if err != nil {
		return err
	}
	return c.send(ctx, method, path, token, in, out)
}

// bearer returns the current token, logging in first if needed.
func (c *Client) bearer(ctx context.Context) (string, error) {
	if c.user == "" {
		return "", nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" {
		return c.token, nil
	}
	var resp struct {
		AccessToken string `json:"access_token"`
	}
	body := map[string]string{"username": c.user, "password": c.pass}
	if err := c.send(ctx, http.MethodPost, "/api/v1/auth/login", "", body, &resp); err != nil {
		return "", fmt.Errorf("login: %w", err)
	}
	c.token = resp.AccessToken
	return c.token, nil
}

func (c *Client) send(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ae := &APIError{Method: method, Path: path, Status: resp.StatusCode}
		var e struct {
			Detail any    `json:"detail"` // a string; an array on 422
			Code   string `json:"code"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if json.Unmarshal(raw, &e) == nil && e.Detail != nil {
			ae.Code = e.Code
			if s, ok := e.Detail.(string); ok {
				ae.Detail = s
			} else {
				d, _ := json.Marshal(e.Detail)
				ae.Detail = string(d)
			}
		}
		return ae
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode: %w", method, path, err)
	}
	return nil
}
