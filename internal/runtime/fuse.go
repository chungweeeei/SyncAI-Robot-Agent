package runtime

import (
	"strings"
	"time"
)

// PromptConfig is the fixed part of the prompt.
type PromptConfig struct {
	SystemPromptBase     string
	SystemGovernance     string
	SystemPromptExamples string
}

// Fuse combines the fixed prompt and each sensor's rendered text into one prompt.
// Pure function: it knows nothing about sensors; the golden test is "the world as the LLM sees it".
// Empty sections are omitted entirely, and empty-string observations are skipped.
func Fuse(cfg PromptConfig, now time.Time, observations []string) string {
	var sections []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			sections = append(sections, s)
		}
	}
	add(cfg.SystemPromptBase)
	if g := strings.TrimSpace(cfg.SystemGovernance); g != "" {
		add("Governance rules:\n" + g)
	}
	add("Current time is " + now.Format("Monday, January 2, 2006 at 3:04 PM") + ".")

	var obs []string
	for _, o := range observations {
		if o = strings.TrimSpace(o); o != "" {
			obs = append(obs, "- "+o)
		}
	}
	if len(obs) > 0 {
		add("Current observations:\n" + strings.Join(obs, "\n"))
	}
	add(cfg.SystemPromptExamples)
	// Not OM1's "What will you do next?": a background agent should do nothing on most ticks.
	add("Decide whether anything needs doing right now. If nothing does, call no tool and reply with the single word IDLE.")
	return strings.Join(sections, "\n\n")
}
