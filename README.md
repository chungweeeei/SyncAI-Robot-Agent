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
waits for the agent. The last 200 lines are served; every line is kept in
`memory/conversation.jsonl`, so a restart keeps the conversation and the ids.

## Memory

The model remembers nothing by itself: every decision starts from a prompt
built again, and what it knows of the past is these three sections of it.

| In the prompt | What | How much | Kept in |
|---|---|---|---|
| `conversation` | What the operator and the agent said, before the command that is waiting | The newest 12 lines, 1500 characters together, 200 a line | `memory/conversation.jsonl` |
| `memory` | Robot events and the agent's tool calls | The newest 10, 300 characters each | `memory/episodes.jsonl` |
| `standing_instructions` | What the operator told it to always follow (`remember`, `forget`) | At most 20 | `memory/notes.json` |

There is one conversation for the robot, shared by everyone who talks to it.
A line older than the newest 12 is still in the file and the console, but the
model no longer sees it: nothing sums the conversation up or searches it. A
command that was waiting when the agent stopped is not carried out after the
restart; it stays in the conversation as a line nobody answered.

A standing instruction steers what the agent decides by itself. It does not
stop a request the operator makes: "go to A" after "don't go to A" goes to A,
in code, and the answer lists the standing instructions, which stay as they
are ("forget ..." removes one). Whether the model keeps a remark as a standing
instruction is its own choice, so the robot going or staying must not hang on
it, and a place that must never be entered is a forbidden zone on the map, not
an instruction here.

What was said is in `conversation` only, never in `memory` too: with an
operator's line in the prompt twice, the model took the old one for a new
command. Every line of `conversation` is read again on every model call, so
its bounds are part of the reply time below.

## Reply time

A reply costs one model call per round: the prompt is read again, then every
token is written at the model's pace. These rules keep that down. They are in
code (`internal/agent`), not in the prompt, so they hold whatever the model:

- A command that is only a stop or a pause ("stop", "取消目前的任務"), exactly
  "go to <a place the map has>" ("去 A 點", "回到 A 點") or exactly a charge
  sentence ("go back to the charger", "回去充電") runs its tool or skill without
  the model (`fastVerb`, `fastMove`). In "cancel that and go to B" the cancel
  runs at once, then the rest is read (`afterCancel`). Anything else is the model's: a question, "don't go to A", a
  place the map does not have, two commands waiting, a robot already on a task.
- An operator's turn ends once `notify_operator` or a tool that moves the robot
  has worked; the model is not asked again. A cancel or a pause does not end it
  ("cancel that and go to B").
- Commands that wait together are dealt with one a turn, oldest first. The model
  is shown the later ones, to skip a command they change or withdraw. A move it did not announce is answered
  with a fixed line ("Going to H (30.9 m).").
- `llm.extra_body.max_tokens` (`config/dog.json`) bounds one reply. A reply
  cut there is answered "I could not settle on an answer to that...", never
  shown half-written and never acted on.
- The instruction quotes the operator's newest message. With the message only
  listed in `operator_inbox`, the model took an earlier operator line for the
  newest one and carried that command out a second time.

A line "reply with the tool call alone, no reasoning" halves what the model
writes and was tried: it then invents coordinates and sends the robot to the
wrong place. Leave the model its notes.

## Layout

| Path | What |
|---|---|
| `internal/runtime` | The loop: a slow timer plus sensor wakes; rebuilds the prompt every tick |
| `internal/inputs` | Sensors: `robot_state`, `task_status` |
| `internal/inbox` | Operator commands over HTTP; a new command interrupts the running decision. Keeps the conversation: a console reads it, the model is shown its tail |
| `internal/agent` | One decision: model, tool calls, results fed back (at most 5 rounds); the rules that end a turn or skip the model |
| `internal/tool` | Tools over the backend REST API, and the guard |
| `internal/skill` | Skills: fixed tool sequences from `config/skills.json`, run by code |
| `internal/memory` | `episodes.jsonl` (what happened: events and tool calls) and `notes.json` (standing instructions) |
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
- A message that is only a stop or a pause, a word or a sentence ("取消目前的任務"),
  is carried out in code, without the model, even when other messages
  follow it, and a message that arrives meanwhile does not interrupt it. So is the
  cancel in "cancel the current task and go to B", before the rest is read.

Design notes: `proposal.md`, `docs/runtime-agent-plan.md`.
