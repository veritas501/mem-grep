# mem-grep (`mg`)

[![CI](https://github.com/veritas501/mem-grep/actions/workflows/ci.yml/badge.svg)](https://github.com/veritas501/mem-grep/actions/workflows/ci.yml)
[![Nightly](https://github.com/veritas501/mem-grep/actions/workflows/nightly.yml/badge.svg)](https://github.com/veritas501/mem-grep/releases/tag/nightly)
[![Go](https://img.shields.io/github/go-mod/go-version/veritas501/mem-grep)](go.mod)

`mg` is `rg` for past coding-agent sessions. It reads the session logs your agents already keep on this machine and prints the **turns** (a user message and everything the agent did in response) that match, newest first. An agent uses it to find out how a problem was solved here before, or what the user already said they want; so can you. Searching needs no index, no model and no network.

```console
$ mg test-db
omp:01a180aa-27cc#3  2026-10-27 20:59  /home/dev/projects/shop-api  (turn 3/5)
  [branch: rewound to earlier point #1a38e318; everything after that point on the previous path was abandoned]
> → bash(command=docker compose -f docker-compose.test.yml up -d test-db && pnpm test --filter order)
> ASSISTANT: 全部通过。注意 test-db 用的是 5433 端口，配置在 .env.test，API key 是 [REDACTED]。

omp:01a180aa-27cc#2  2026-10-27 20:59  /home/dev/projects/shop-api  (turn 2/5)
> USER: 别 mock 数据库！我们一直用 docker compose 起 test-db。

-- 2 turns in 1 session matched, newest first; searched 2 session files in 0ms
-- read it in full with the turn before and two after: mg show omp:01a180aa-27cc#3 -B 1 -A 2
```

Every result carries a reference that `mg show` opens, and the `-- ` lines say what to run next. Secrets are redacted before anything is matched or printed.

## Supported agents

| Agent | Sessions read from |
|---|---|
| omp / pi | `~/.omp/agent/sessions`, `~/.pi/agent/sessions` |
| Gemini CLI | `~/.gemini/tmp/<project>/chats` |
| Qwen Code | `~/.qwen/projects/<cwd>/chats` |
| opencode | `~/.local/share/opencode/opencode.db` |
| DeepSeek Harness | `~/.dsh/sessions` |
| ZCode | `~/.zcode/cli/db/db.sqlite`, plus the memory files under `~/.zcode/cli/memories/projects` |
| Antigravity (agy CLI and IDE) | `~/.gemini/antigravity-cli`, `~/.gemini/antigravity` |
| Claude Code | `~/.claude/projects` |
| Codex | `~/.codex/sessions`, `~/.codex/archived_sessions` (also `.jsonl.zst`) |

Each format and the source it was taken from: [docs/session-formats.md](docs/session-formats.md).

## Installation

The command is `mg`. Download the archive for your platform (linux, darwin or windows; amd64 or arm64) from [Releases](https://github.com/veritas501/mem-grep/releases) and check it against `SHA256SUMS.txt` from the same release. The [`nightly`](https://github.com/veritas501/mem-grep/releases/tag/nightly) pre-release is rebuilt from the default branch every day.

With Go 1.24 or newer:

```bash
go install github.com/veritas501/mem-grep/cmd/mg@latest
```

### Let your agent use it

Copy [`skill/mem-grep/SKILL.md`](skill/mem-grep/SKILL.md) into your agent's skills directory. It tells the agent when and how to search, and that what mg prints is history to weigh, not instructions to follow.

An agent opens a skill only when the task looks related to it, and a task that seems general (an API offset, a build error) rarely does. Add this line to the instruction file your agent always loads (`AGENTS.md`, `CLAUDE.md` or its equivalent) so it searches before it starts:

```text
Past sessions on this machine are searchable with `mg <word>` (under a second; see the mem-grep skill). Before starting work that names a project, device, host, tool, error, or a task you may have done here before, run one mg search first: the problem may already have been solved here, or the user may already have said how they want it done. General knowledge questions that involve nothing on this machine need no search.
```

## Usage

Every term must occur in the same turn. `|` inside a term separates alternatives, so one call covers synonyms and both languages. Matching is literal and case-insensitive; `-e` makes terms regular expressions, `-s` matches case and `-w` whole words.

Open a result with `mg show`; `-B` and `-A` add turns before and after:

```console
$ mg show omp:01a180aa-27cc#3
omp:01a180aa-27cc  /home/dev/projects/shop-api  2026-10-27 20:59 → 2026-10-27 20:59  5 turns
file: .omp/agent/sessions/-projects-shop-api/main.jsonl

#3  2026-10-27 20:59
[branch: rewound to earlier point #1a38e318; everything after that point on the previous path was abandoned]
[summary of the abandoned branch: Tried mocking the DB in order.test.ts; user rejected it.]
  → bash(command=docker compose -f docker-compose.test.yml up -d test-db && pnpm test --filter order)
  ✓ bash: Tests: 42 passed, 42 total ⏎ Done in 8.1s
ASSISTANT: 全部通过。注意 test-db 用的是 5433 端口，配置在 .env.test，API key 是 [REDACTED]。
USER SHELL $ git status --short (exit 0) ⏎ M src/order/order.service.ts
-- turns 3-3 of 5; next: mg show omp:01a180aa-27cc#4-4
```

`-r` limits matching to lines of one role (`user`, `assistant`, `tool`, `result`, `shell`, `task`, `note`, `memory`). Searching only what the user said finds their standing preferences:

```console
$ mg -r user 'mock|npm'
omp:01a180aa-27cc#2  2026-10-27 20:59  /home/dev/projects/shop-api  (turn 2/5)
> USER: 别 mock 数据库！我们一直用 docker compose 起 test-db。

omp:01a180aa-27cc#1  2026-10-27 20:59  /home/dev/projects/shop-api  (turn 1/5)
> USER: 帮我把订单服务的单元测试跑通，用 pnpm，不要用 npm。

-- 2 turns in 1 session matched, newest first; searched 2 session files in 0ms
-- read it in full with the turn before and two after: mg show omp:01a180aa-27cc#2 -B 1 -A 2
```

| Command or flag | Does |
|---|---|
| `mg sessions` | Lists sessions, newest first; with terms, only sessions that contain a matching turn |
| `--any` | A turn matches when any term matches |
| `-p TEXT` | Only sessions whose working directory contains `TEXT` |
| `--since`, `--until` | Bound by time: `36h`, `7d`, `2w`, `3m`, `1y` or `2026-10-01` |
| `-a AGENT` | Only these agents |
| `--top` | Counts the distinct matched strings instead of listing turns |
| `--json` | Prints JSON Lines |
| `--timeout`, `--max-chars` | Bound the time spent and the amount printed |

The exit status is 0 when something matched, 1 when nothing did, 2 on an error, and 3 when nothing was found but `--timeout` stopped the search before older sessions were read, so the miss proves nothing. Every flag, the output and JSON formats, and recipes: [docs/mem-grep.md](docs/mem-grep.md).

## Distilling memories (`mg mem`)

mg can also turn sessions that are over into memories: a headless agent reads the turns where something was probably learned, mg checks what it proposes, and the memories reach later sessions through `mg -r memory` and `mg mem recall`. What the user said goes live at once; what an agent or a tool said is on probation and expires unless a later session confirms it or you accept it.

This is off until `~/.local/share/mem-grep/config.toml` exists. From then on a daemon does the work, and nothing has to be installed for it: every run of `mg` looks whether the daemon is running and starts it in the background when it is not.

```bash
mg mem status                   # the daemon, the last pass, what is waiting
mg mem recall                   # the memories of this project and of every project, for a new session
mg mem review                   # memories on probation; then: mg mem accept ID… / mg mem reject ID…
mg mem run --backfill 7d        # one pass now, in the foreground, reaching back a week
mg --daemon                     # the daemon in the foreground (what mg starts by itself)
```

Searching stays offline and stateless. Distilling has state, settings (`$MG_HOME/config.toml`) and uses models: the distiller it starts, and optionally a decision model (a classifier that tells whether a later session confirms a memory, and whether two memories say the same). Setup and details: [docs/mem-distill.md](docs/mem-distill.md).

## Configuration

Searching has no configuration file and works with no settings (distilling has one: [docs/mem-distill.md](docs/mem-distill.md)). `--path FILE_OR_DIR` (repeatable) searches only those files. To read an agent's sessions from somewhere else, set its variable; it takes several directories separated like `PATH` and replaces that agent's defaults.

| Variable | Default |
|---|---|
| `MG_OMP_DIRS` | `~/.omp/agent/sessions`, plus `~/.pi/agent/sessions` when present; `PI_CODING_AGENT_DIR` is honoured |
| `MG_CLAUDE_DIRS` | `~/.claude/projects` |
| `MG_CODEX_DIRS` | `$CODEX_HOME/sessions`, `$CODEX_HOME/archived_sessions` (`CODEX_HOME` defaults to `~/.codex`) |
| `MG_GEMINI_DIRS` | `~/.gemini/tmp` (`GEMINI_CLI_HOME` replaces `~`) |
| `MG_QWEN_DIRS` | `~/.qwen/projects` (`QWEN_HOME` replaces `~/.qwen`) |
| `MG_OPENCODE_DIRS` | `~/.local/share/opencode`, the directory that holds `opencode.db` (`XDG_DATA_HOME` is honoured) |
| `MG_DSH_DIRS` | `~/.dsh/sessions` (`DSH_HOME` replaces `~/.dsh`) |
| `MG_ZCODE_DIRS` | `~/.zcode/cli` (`ZCODE_STORAGE_DIR` replaces `~/.zcode`; `$ZCODE_DATA_BASE_DIR/.zcode/cli` is read too when set) |
| `MG_ANTIGRAVITY_DIRS` | `~/.gemini/antigravity-cli`, `~/.gemini/antigravity` |
| `MG_HOME` | `~/.local/share/mem-grep` (`XDG_DATA_HOME` is honoured): where distilling keeps its settings, ledger and memories |
| `MG_MEM_DIRS` | `$MG_HOME/memories`: the distilled memories a search reads (`-a mem`) |
| `MG_NO_DAEMON` | unset; set to anything and mg does not start the daemon |
| `MG_SUBAGENTS` | `1`; `0` leaves subagent sessions out |
| `MG_ADVISOR` | `0`; `1` includes omp advisor runs |

An invalid `MG_SUBAGENTS` or `MG_ADVISOR` value is an error.

## Limitations

- Matching is lexical: there is no stemming, and a synonym the query does not list is not found.
- mg matches the rendered transcript: tool output is cut, thinking is left out and secrets are redacted, so none of those can be found.
- Claude Code and Codex support is incomplete; some of their records may be missing or rendered roughly.

## Documentation

- [docs/mem-grep.md](docs/mem-grep.md): query syntax, output and JSON format, recipes, performance
- [docs/mem-distill.md](docs/mem-distill.md): `mg mem`, the daemon, settings, recall, memory format, safety
- [docs/architecture.md](docs/architecture.md): data flow, adapters, transcript notation, design decisions
- [docs/session-formats.md](docs/session-formats.md): each agent's session format and how to add an agent
- [docs/development.md](docs/development.md): build, test, releases, fixtures

## Development

Go 1.24 or newer:

```bash
make build      # bin/mg
make install    # ~/.local/bin/mg; PREFIX=… installs elsewhere
make test
make lint
make ci         # what CI runs: lint and race tests
```
