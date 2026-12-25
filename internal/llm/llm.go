// Package llm talks to a local model through the OpenAI-compatible
// chat-completions API (Ollama, llama.cpp's llama-server, vLLM all serve it),
// so swapping the model or the server is a config change.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
)

// Message is one chat message in the OpenAI wire format.
type Message struct {
	Role       string     `json:"role"` // system | user | assistant | tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`

	// Cut marks a reply the server ended at max_tokens: what is there is half a thought.
	Cut bool `json:"-"`
}

// ToolCall is a function call the model asked for.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // always "function"
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"` // a JSON object, encoded as a string
	} `json:"function"`
}

// LLM is one chat-completion call. tools are OpenAI tool schemas.
type LLM interface {
	Chat(ctx context.Context, msgs []Message, tools []json.RawMessage) (Message, error)
}

// Config selects the server and the model.
type Config struct {
	BaseURL string        // e.g. http://localhost:11434/v1
	Model   string        // e.g. qwen3.5:9b
	APIKey  string        // optional; local servers ignore it
	Timeout time.Duration // whole request, including generation

	// ExtraBody is merged into every request. It carries the server-specific
	// switch that turns thinking off, e.g. {"reasoning_effort": "none"} on
	// Ollama or {"chat_template_kwargs": {"enable_thinking": false}} on vLLM.
	ExtraBody map[string]any
}

// Client is an LLM backed by an OpenAI-compatible server.
type Client struct {
	cfg  Config
	http *http.Client
}

func New(cfg Config) *Client {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout}}
}

// Chat sends the conversation and returns the assistant's message.
// tool_choice is left out on purpose: Ollama does not support it.
func (c *Client) Chat(ctx context.Context, msgs []Message, tools []json.RawMessage) (Message, error) {
	body := map[string]any{"model": c.cfg.Model, "messages": msgs, "stream": false, "temperature": 0}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	maps.Copy(body, c.cfg.ExtraBody)
	raw, err := json.Marshal(body)
	if err != nil {
		return Message{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Message{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return Message{}, fmt.Errorf("llm: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Message{}, fmt.Errorf("llm: decode: %w", err)
	}
	if len(out.Choices) == 0 {
		return Message{}, fmt.Errorf("llm: response has no choices")
	}
	msg := out.Choices[0].Message
	msg.Cut = out.Choices[0].FinishReason == "length"
	return msg, nil
}
