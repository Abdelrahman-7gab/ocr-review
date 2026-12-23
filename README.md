# ocr-review

A skill for coding agents ([Claude Code](https://claude.com/claude-code), Codex, Antigravity,
Gemini CLI) that runs [Open Code Review](https://github.com/alibaba/open-code-review)'s own `ocr review`,
unmodified, with the agent's own subagents as its model. It uses that agent's subscription and
needs no API key or OCR model provider.

## How it works

`build.sh` builds OCR's CLI from OCR's Go source at the release `go.mod` pins (`go.sum`
checks the download) and adds our bridge, [`bridge/bridge.go`](bridge/bridge.go) and a small
per-OS process check. Three lines of OCR's are routed through it: the model endpoint and client in `shared.go` and
the tool registry in `review_cmd.go`. The build stops if any of them ever changes.

With `--provider claude-code` (the bridge's name, whichever agent runs it) the bridge replaces OCR's HTTP model client:
- Every request OCR makes is written to a prompt file: grouping, plan (only with `--plan`), each review round,
  re-location, the review filter, memory compression.
- A subagent answers it.
- The answer goes back into OCR as the model's response.
- In a review round, the subagent investigates only through OCR's own read tools
  (`file_read`, `file_read_diff`, `code_search`, `file_find`). It calls them with
  `ocr bridge tool`, which has the running review execute them with the tool set OCR built
  for it: the same snapshot, the same old/new sides and the same output limits OCR's model
  gets. Turns count against OCR's limit (100 by default) and end with OCR's final-round
  message. Repeated failures escalate as in OCR.

Everything else is OCR's own code, unchanged: file selection, diff loading and workspace
snapshots, rules and background, grouping, prompts, token budgets, comment positioning,
rounds, stop rules and the result JSON. Any other provider goes through OCR's client
untouched.

## Install

```bash
brew install go        # Windows: winget install GoLang.Go; or https://go.dev/dl
git clone https://github.com/Abdelrahman-7gab/ocr-review ~/.claude/skills/ocr-review
~/.claude/skills/ocr-review/build.sh
```

On Windows, run `build.sh` in Git Bash.

Other agents use the same folder through a link, so there is one copy to update:

| Agent | Link to the folder |
|---|---|
| Codex, Gemini CLI | `~/.agents/skills/ocr-review` |
| Antigravity | `~/.gemini/config/skills/ocr-review` |

```bash
mkdir -p ~/.agents/skills && ln -s ~/.claude/skills/ocr-review ~/.agents/skills/ocr-review
```

On Windows, make a junction instead, in PowerShell:

```powershell
New-Item -ItemType Junction -Path "$HOME\.agents\skills\ocr-review" -Target "$HOME\.claude\skills\ocr-review"
```

Then ask the agent for "an OCR review of this branch against main".
[SKILL.md](SKILL.md) is the procedure it follows.

A team rulebook goes in an OCR rule file, as in OCR:

```json
{"rules": [{"path": "**/*", "rule": "/abs/path/code-rules.md", "merge_system_rule": true}]}
```

## What differs from OCR

These are necessary because the model is a coding agent's subagent, not an API call:

- **One answer per review round.** OCR's model gets each tool result back in the same
  conversation. A subagent instead runs OCR's tools through `ocr bridge tool` during its
  turn, then hands OCR all its `code_comment` calls and `task_done` in one answer. OCR's
  session history therefore shows that final answer, not each read. OCR does not see the
  tool calls in its tool-call statistics, though the bridge still counts them against the
  turn limit.
- **Instructions on top of OCR's prompt.** Each prompt ends with a short `<harness>` block
  that tells the subagent how to call the tools and where to write its answer.
- **Retries.** A subagent that writes no answer is run once more. Then the request fails,
  standing in for OCR's HTTP retries.
- **Token usage** reads 0 in OCR's result: subagents do not report tokens back to OCR.

Choices, each optional:

- **Model.** One model for every request in a run: `opus` (default) or `sonnet` in Claude Code, the
  session's model in other agents.
- **Extra check** (only when asked): a subagent re-checks critical and high findings against
  the code. Rejected findings are listed apart, and OCR's original severity is kept.

## Keeping up with OCR

A daily GitHub Action (`.github/workflows/upstream-check.yml`) compares `go.mod` with OCR's
newest release. When a release is newer, it builds that release with the bridge
(`./build.sh --force --test`) and opens an `upstream-update` issue. The issue says whether the
bump is clean and includes:
- the build log, if the build fails
- diffs of the OCR files the bridge depends on (listed in `.github/upstream.json`)
- the prompt and pipeline changes that come with the bump

One issue per release; a newer one closes the older. Every push also builds and runs the
bridge tests.

To move to a new release:

```bash
go get github.com/alibaba/open-code-review@vX.Y.Z && go mod tidy && ./build.sh --force --test
```

## Licence and attribution

Apache License 2.0 ([LICENSE](LICENSE)). This repository holds only the bridge and the build
script; `build.sh` fetches Open Code Review's source (Apache-2.0) from its official module
path. [NOTICE](NOTICE) has the details. This project is not affiliated with Alibaba Group or
the Open Code Review project.
