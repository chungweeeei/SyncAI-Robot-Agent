// Package config loads the agent's JSON config file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
)

type Config struct {
	Name  string  `json:"name"`
	Hertz float64 `json:"hertz"` // base tick rate; wakes come on top of it

	// DryRun makes every state-changing tool report instead of act.
	// Keep it true until the tool-call eval on the robot looks safe.
	DryRun bool `json:"dry_run"`

	// ChargeAtPct is the battery level (percent) at or below which the agent
	// goes to charge on its own.
	ChargeAtPct int `json:"charge_at_pct"`

	Backend struct {
		URL      string `json:"url"`
		Username string `json:"username"` // empty: no login
		Password string `json:"password"`
	} `json:"backend"`

	LLM struct {
		BaseURL        string         `json:"base_url"`
		Model          string         `json:"model"`
		APIKey         string         `json:"api_key"`
		TimeoutSeconds float64        `json:"timeout_seconds"`
		ExtraBody      map[string]any `json:"extra_body"`
	} `json:"llm"`

	Inbox struct {
		Addr  string `json:"addr"`
		Token string `json:"token"`
	} `json:"inbox"`

	MemoryDir  string `json:"memory_dir"`
	SkillsFile string `json:"skills_file"`

	SystemPromptBase     string `json:"system_prompt_base"`
	SystemGovernance     string `json:"system_governance"`
	SystemPromptExamples string `json:"system_prompt_examples"`
}

// Load reads, expands ${VAR:-default} and validates the config.
// Unknown keys are refused: a misspelled "dry_run" must not silently mean false.
func Load(path string) (Config, error) {
	var c Config
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(bytes.NewReader(expandEnv(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c Config) Validate() error {
	switch {
	case c.Name == "":
		return errors.New("name is required")
	case c.Hertz <= 0 || c.Hertz > 10:
		return errors.New("hertz must be in (0, 10]")
	case c.ChargeAtPct <= 10 || c.ChargeAtPct > 100:
		return errors.New("charge_at_pct must be in (10, 100]") // 10 is CRITICAL
	case c.SystemPromptBase == "":
		return errors.New("system_prompt_base is required")
	case c.LLM.Model == "":
		return errors.New("llm.model is required")
	case c.LLM.TimeoutSeconds <= 0:
		return errors.New("llm.timeout_seconds must be positive")
	case c.Inbox.Addr == "":
		return errors.New("inbox.addr is required")
	}
	for name, raw := range map[string]string{"backend.url": c.Backend.URL, "llm.base_url": c.LLM.BaseURL} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s must be an http(s) URL, got %q", name, raw)
		}
	}
	return nil
}

var envRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*):-([^}]*)\}`)

// expandEnv replaces ${VAR:-default} with the environment value, or the
// default when VAR is unset or empty. Only this form is expanded (not os.Expand):
// "$5" in a prompt and "${name}" in other files must stay as written.
func expandEnv(raw []byte) []byte {
	return envRe.ReplaceAllFunc(raw, func(m []byte) []byte {
		sub := envRe.FindSubmatch(m)
		if v := os.Getenv(string(sub[1])); v != "" {
			return []byte(v)
		}
		return sub[2]
	})
}
