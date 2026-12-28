// Command agent runs the robot's background agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/agent"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/backend"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/config"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inbox"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/inputs"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/llm"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/memory"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/runtime"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/skill"
	"github.com/chungweeeei/SyncAI-Robot-Agent/internal/tool"
)

func main() {
	configPath := flag.String("config", "config/dog.json", "path to the config file")
	printPrompt := flag.Bool("print-prompt", false, "print every tick's prompt to stdout")
	debug := flag.Bool("debug", false, "log at debug level")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := run(*configPath, *printPrompt, log); err != nil {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func run(configPath string, printPrompt bool, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Sensors poll every second or two, so their requests time out sooner
	// than a tool's, which may wait on the planner.
	sensorBE := backend.NewClient(cfg.Backend.URL, time.Second).WithLogin(cfg.Backend.Username, cfg.Backend.Password)
	toolBE := backend.NewClient(cfg.Backend.URL, 10*time.Second).WithLogin(cfg.Backend.Username, cfg.Backend.Password)

	robotCfg := inputs.DefaultRobotStateConfig().WithChargeAt(cfg.ChargeAtPct)
	robot := inputs.NewRobotState(sensorBE, robotCfg)
	tasks := inputs.NewTaskStatus(sensorBE, inputs.DefaultTaskStatusConfig())
	box, err := inbox.New(cfg.Inbox.Addr, cfg.Inbox.Token, cfg.DryRun, filepath.Join(cfg.MemoryDir, "conversation.jsonl"), log)
	if err != nil {
		return fmt.Errorf("conversation: %w", err)
	}
	mem, err := memory.OpenLog(filepath.Join(cfg.MemoryDir, "episodes.jsonl"), 10)
	if err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	notes, err := memory.OpenNotes(filepath.Join(cfg.MemoryDir, "notes.json"))
	if err != nil {
		return fmt.Errorf("notes: %w", err)
	}
	trace, err := os.OpenFile(filepath.Join(cfg.MemoryDir, "trace.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("trace: %w", err)
	}
	defer trace.Close()

	reg := tool.NewRegistry(cfg.DryRun)
	if err := reg.Add(tool.Builtin(tool.Deps{
		BE: toolBE, Robot: robot.Current, Notify: box.Notify,
		WaitTimeout: 20 * time.Second, WaitPoll: 500 * time.Millisecond,
	})...); err != nil {
		return err
	}
	if err := reg.Add(notes.Tools()...); err != nil {
		return err
	}
	if cfg.SkillsFile != "" {
		if err := skill.Load(cfg.SkillsFile, reg); err != nil {
			return err
		}
	}

	ag := &agent.Agent{
		LLM: llm.New(llm.Config{
			BaseURL: cfg.LLM.BaseURL, Model: cfg.LLM.Model, APIKey: cfg.LLM.APIKey,
			Timeout: time.Duration(cfg.LLM.TimeoutSeconds * float64(time.Second)), ExtraBody: cfg.LLM.ExtraBody,
		}),
		Tools: reg, Inbox: box, Mem: mem, Log: log, Trace: trace, MaxRounds: 5,
		Robot: robot.Current, ChargeLevels: robotCfg.BatteryThresholds,
		Standing: notes.List,
		ActiveTasks: func(ctx context.Context) ([]string, error) {
			list, err := toolBE.GetActiveTasks(ctx)
			ids := make([]string, 0, len(list.Tasks))
			for _, t := range list.Tasks {
				ids = append(ids, t.ID)
			}
			return ids, err
		},
	}

	opts := runtime.DefaultOptions()
	opts.Hertz = cfg.Hertz
	// A new operator command interrupts whatever the agent is deciding.
	opts.Preempt = func(reason string) bool { return reason == inbox.WakeReason }
	opts.OnTick = func(ctx context.Context, t runtime.Tick) {
		if printPrompt {
			fmt.Printf("===== tick %d [%s] [%s] =====\n%s\n\n", t.N, t.Trigger, strings.Join(t.Reasons, ", "), t.Prompt)
		}
		ag.OnTick(ctx, t)
	}

	log.Info("agent starting", "name", cfg.Name, "dry_run", cfg.DryRun, "model", cfg.LLM.Model, "backend", cfg.Backend.URL)
	// The conversation before the commands that are waiting: the model reads
	// them in the order they were said.
	sensors := []inputs.Sensor{box.History(), box, robot, tasks, notes, mem}
	return runtime.New(sensors, runtime.PromptConfig{
		SystemPromptBase:     cfg.SystemPromptBase,
		SystemGovernance:     cfg.SystemGovernance,
		SystemPromptExamples: cfg.SystemPromptExamples,
	}, log, opts).Run(ctx)
}
