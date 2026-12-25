# SyncAI-Robot-Agent

The robot's background agent: it watches the robot and its tasks, takes text
commands from an operator, and acts through goal-level tasks on
[SyncAI-Robot-Backend](https://github.com/chungweeeei/SyncAI-Robot-Backend)'s
REST API. A local model (any OpenAI-compatible server) makes the decisions;
safety stays in the navigation stack.

## Run

```sh
ollama serve &                 # or any OpenAI-compatible server
ollama pull qwen3.5:9b         # the model tag is AGENT_LLM_MODEL
SYNCAI_BACKEND_URL=http://<robot>:3000 \
SYNCAI_BACKEND_USER=<user> SYNCAI_BACKEND_PASSWORD=<password> \
make run
```

`config/dog.json` starts with `"dry_run": true`: the agent decides and logs,
but every state-changing tool only reports what it would have done.

Or in a container, on the host's network (the backend and the model server
stay outside it):

```sh
cp .env.example .env           # the backend login
docker compose up -d --build
docker compose exec agent tail -f memory/trace.jsonl   # every decision
```

`config/` is mounted: after editing it, `docker compose restart agent`.

Talk to it:

```sh
curl -X POST localhost:8090/command -d '{"text":"go to the door"}'
curl -X POST localhost:8090/command -d '{"text":"stop"}'      # no model involved
curl -X POST localhost:8090/command -d '{"text":"go to A"}'   # a place the map has: no model either
curl localhost:8090/messages                                # what it told you
curl 'localhost:8090/conversation?after=0'                  # both sides, for a console
```

`/conversation` is what the operator console reads (through `syncai_backend`,
never straight from a browser): `{"entries": [{"id", "role", "text", "at"}],
"busy", "dry_run"}`. `role` is `operator` or `agent`; `after` is the last `id`
the caller has, so a poll gets only what is new. `busy` is true while a command
waits for the agent. The last 200 lines are kept, in memory only: a restart
starts an empty conversation.

## Reply time

A reply costs one model call per round: the prompt is read again, then every
token is written at the model's pace. These rules keep that down. They are in
code (`internal/agent`), not in the prompt, so they hold whatever the model:

- A command that is exactly a stop word, exactly "go to <a place the map has>"
  ("去 A 點", "回到 A 點") or exactly a charge sentence ("go back to the
  charger", "回去充電") runs its tool or skill without the model (`fastVerb`,
  `fastMove`). Anything else is the model's: a question, "don't go to A", a
  place the map does not have, two commands waiting, a robot already on a task,
  any command while a standing instruction exists.
- An operator's turn ends once `notify_operator` or a state-changing tool has
  worked; the model is not asked again. A move it did not announce is answered
  with a fixed line ("Going to H (30.9 m).").
- `llm.extra_body.max_tokens` (`config/dog.json`) bounds one reply. A reply
  cut there is answered "I could not settle on an answer to that...", never
  shown half-written and never acted on.
- The instruction quotes the operator's newest message. With the message only
  listed in `operator_inbox`, the model took the last operator line of its
  memory for the newest one and carried that command out a second time.

A line "reply with the tool call alone, no reasoning" halves what the model
writes and was tried: it then invents coordinates and sends the robot to the
wrong place. Leave the model its notes.

## Layout

| Path | What |
|---|---|
| `internal/runtime` | The loop: a slow timer plus sensor wakes; rebuilds the prompt every tick |
| `internal/inputs` | Sensors: `robot_state`, `task_status` |
| `internal/inbox` | Operator commands over HTTP; a new command interrupts the running decision. Keeps the conversation a console reads |
| `internal/agent` | One decision: model, tool calls, results fed back (at most 5 rounds); the rules that end a turn or skip the model |
| `internal/tool` | Tools over the backend REST API, and the guard |
| `internal/skill` | Skills: fixed tool sequences from `config/skills.json`, run by code |
| `internal/memory` | `episodes.jsonl` (what happened) and `notes.json` (standing instructions) |
| `internal/llm` | OpenAI-compatible chat client |

## Rules the guard enforces

- No task while the robot is ESTOP, DAMPING, not in AUTO, or its data is stale.
- ERROR and UNINITIALIZED are released by a human; the agent has no tool for it.
- With no operator command waiting, the model can start and resume nothing.
- A battery at `charge_at_pct` (`config/dog.json`) or below starts
  `return_to_charge` in code, not by the model: once there and once more at each
  lower level (20, 10 %), and only after a human's task has ended.
- The agent cancels or pauses a human's task only on an operator's command.
- Cancel and pause are never blocked by the robot's state.

Design notes: `proposal.md`, `docs/runtime-agent-plan.md`.
