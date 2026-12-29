package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShippedConfigLoads(t *testing.T) {
	t.Setenv("SYNCAI_BACKEND_URL", "http://dog:3000")
	t.Setenv("AGENT_LLM_MODEL", "") // empty falls back to the default
	c, err := Load("../../config/dog.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend.URL != "http://dog:3000" || c.LLM.Model != "qwen3.5:9b" || !c.DryRun || c.LLM.ExtraBody["reasoning_effort"] != "none" {
		t.Fatalf("config = %+v", c)
	}
	// Only ${VAR:-default} is expanded: prompt text keeps its own "$" and "${x}".
	if got := string(expandEnv([]byte(`costs $5, ${name}, ${UNSET_VAR_X:-d}`))); got != `costs $5, ${name}, d` {
		t.Fatalf("expandEnv = %q", got)
	}
}

func TestLoadRejects(t *testing.T) {
	good, err := os.ReadFile("../../config/dog.json")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][2]string{
		"unknown key":     {`"dry_run": true`, `"dry_runn": true`},
		"hertz zero":      {`"hertz": 0.033`, `"hertz": 0`},
		"hertz high":      {`"hertz": 0.033`, `"hertz": 11`},
		"no charge level": {`"charge_at_pct": 30`, `"charge_at_pct": 0`},
		"bad url":         {`http://localhost:3000`, `localhost:3000`},
	}
	for name, c := range cases {
		if !strings.Contains(string(good), c[0]) {
			t.Fatalf("%s: fixture text %q not in dog.json", name, c[0])
		}
		path := filepath.Join(t.TempDir(), "c.json")
		_ = os.WriteFile(path, []byte(strings.Replace(string(good), c[0], c[1], 1)), 0o644)
		if _, err := Load(path); err == nil {
			t.Errorf("%s: Load accepted it", name)
		}
	}
}
