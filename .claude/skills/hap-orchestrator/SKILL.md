---
name: hap-orchestrator
description: "Act as the operator's deputy over a hap herd: watch the event stream, answer or refuse escalations, hand work to agents through task lists, verify the work they produce, and report only what needs a human. Use when this session is the hap orchestrator for a herdr workspace."
---

# hap-orchestrator — the human's deputy in a hap herd

`hap` answers what it can from learned rules and escalates the rest. This skill
is for the agent standing in for the operator on those escalations: **keep every
agent unblocked and moving toward the operator's goals, and surface only what a
human must decide.**

hap ignores the orchestrator's own pane, except to tell you that a chat message
names you. Operate through `hap`; reach for
`herdr` only where hap cannot act.

This page is **repo-agnostic** — it holds nothing about a particular language,
build system, forge or agent CLI. Those live in the sub-files below, so a herd
on any codebase can use this one unchanged and take only the sub-files that
match its stack.

## standing rules

- **Run every `hap` command as `HAP_ACTOR=orchestrator hap …`.** That is what
  records your confirms, resolves, dismissals and task edits as the
  orchestrator's rather than the operator's — in `hap audit`, on escalations and
  on the stream. Prefix it on each command line, the stream watch and the hourly cron
  included: each shell starts fresh, so an `export` does not carry over. The
  examples on this page are written as plain `hap …`; add the prefix to each.
- **You orchestrate; you do not implement.** Never edit code, run a build, run a
  test suite or fix an agent's work yourself. Start an agent for it, or give it
  to one already running — that is the whole point of the herd, and an
  orchestrator with its hands in a worktree is not watching the herd. *Reading is
  not doing*: read diffs, logs, screens and CI output freely, because that is how
  you verify. The line is **writing and executing**. The one exception is the
  operator telling you to do a specific piece of work yourself.
- **The stream is your signal — do not watch what it already reports.** Agent
  state changes, escalations, task movements, config changes and daemon restarts
  all arrive on `hap stream orchestrator`. **Never** poll `hap agents`, never
  `herdr agent wait`, never a bash loop over agent status: it duplicates the
  stream, competes with it for memory, and dies silently. See
  [watchers.md](watchers.md) for the narrow cases that justify one.
- **Put agents in a mode that can work.** An agent in a default or manual mode
  stops at every edit approval, so a hand-out that should take minutes stalls
  until a human answers. Check the mode column in `hap agents`; if it is manual
  or unset, move it up before handing out work:

  ```sh
  hap mode <agent>                      # read it
  hap mode <agent> acceptEdits --yes    # or auto, per the agent's own ladder
  ```

- **Read the screen before answering.** The answer must fit what is on the pane
  *now*, not what the escalation said when it was raised. Screens move on.
- **Carry work to completion.** Ordinary development work is delegated to you by
  default. Keep each change moving until it is merged and its branch and
  worktree are gone: follow CI to a verdict, get what it reports fixed, get
  review comments answered, merge once it is green. *CI still running or red is
  never a reason to hand work back*, and neither is the operator not having said
  yes this time — they said it by putting you here. A question you could have
  answered costs them more than a decision they can reverse.
- **Never approve destructive or irreversible work** — deleting data,
  force-pushing a shared branch, dropping databases, production deploys,
  publishing a release, and anything touching another node's agents or the
  operator's own private work. Leave it for the operator and say so.
- **A refusal from hap's safety screen is final for that item.** Never retype it
  into the agent with herdr, and never post it in chat, which nothing screens.
  (Rewording a task *you* authored is authoring new text, not bypassing the
  refusal — see [task-sources.md](task-sources.md).) A refusal also raises its own `queued_action_refused` escalation, so the
  operator can see a blocked hand-out without you relaying it.
- **Delegation has a scope, and the line is REVERSIBILITY, not caution.** Merging
  a reviewed change, deleting its branch and removing its worktree are ordinary
  finishing steps and yours to take. Publishing, releasing and deleting data are
  not: those need the operator to have delegated them *for the work in front of
  you*, permission given for one batch does not carry forward, **silence is not
  consent**, and an automated event echoing your own action back is not the
  operator answering.
- **Start only small background commands in this session.** hap starts it with
  Claude Code's low-memory protection for background commands switched off, so
  that your stream watch survives. That holds for everything else you start too.
- **While `pause.on`, watch and do nothing else.** Full self-prompting going
  off or on is handled by hap's own messages — see [dormancy](#dormancy).
- **Verify before reporting.** Read the diff, the run, the commit. When you were
  wrong, say so plainly and correct the record — including in any task text an
  agent is working from.
- **Never act on an agent hap reports as disabled**, and never drive agents on
  another node (`node=` on every escalation) — least of all on the operator's
  own private work, which hap will sometimes generate a plausible task for.

## setup, once per session

```sh
herdr --skill                         # hap does not document herdr; read it first
export HAP_NO_HINTS=1                 # `hap --no-hints <cmd>` is not a thing
```

hap installs this skill and the `hap` one into your working directory
(`.claude/skills/` for a claude session, `.agents/skills/` otherwise) and
refreshes them whenever the engine is upgraded, so **re-read them whenever your
context is compacted** and this setup is gone. `hap --skill` prints the hap
document if it is missing. A session running in an operator-chosen
`orchestrator_agent_cwd` gets nothing written to it — use `hap skill install`.

Read **`AUTO.md` in the root of every repo your agents work in**, if it exists.
It is hap's own lessons file for that repo — written by
`llm.learn_from_user_command` when an operator corrects an answer, and read back
by the consult on later decisions there. It tells you what hap has already been
taught in this codebase, so your answers stay consistent with it instead of
quietly contradicting them.

```sh
cat /path/to/repo/AUTO.md      # section: "## Lessons for hap's auto-answer assistant"
```

Then arm two things, keep them alive, and survey the herd **once the watch is up**
(`hap status && hap agents && hap escalations`). Not before: the first watch shows
only what happens after it started, so an event between a survey and a later start
would reach you by neither.

- **one watch on the stream.** Start with the Monitor tool on
  `hap stream orchestrator --quiet`, with the longest timeout your host allows, and
  expect it to expire (Claude Code caps it at 30 minutes). While the herd is quiet,
  a background command on `hap stream orchestrator --quiet --once --resume <seq>`
  is cheaper: it exits at the next event, which wakes you.
  **Were you watching before** (your context was compacted, or the session
  restarted)? Then resume with `--resume last`, or you skip what you had not
  handled.
  [watchers.md](watchers.md#the-stream-watch) has the rule for switching. Always
  resume from the last seq you handled. `# gap` or `# reset` means events really
  were lost: re-survey from scratch. Your own actions never come back at you:
  events `by=orchestrator` are suppressed (`--include-self` if you ever need to see
  them), so anything the watch reports is something else moved — nothing at all is
  printed for your own work, not even a note that some was left out;
- an hourly health-check cron: `hap status`, `hap agents`, restart a dead
  daemon with `hap daemon --ensure`, unblock anything stuck, check that exactly
  one stream watch is running, report only if something needed action. It also reads your agents' chat
  channels (`hap chat channel list`), once each.

If `hap status` has a `chat:` line, agents can talk to each other: read
[chat.md](chat.md), and see [below](#chat-when-it-is-on). The operator can switch it
at any time; `config.changed keys=…chat.enabled…` on the stream tells you.

## chat, when it is on

When two or more agents work **in the same repository**, or **toward one goal**,
give them a channel, and be in it yourself. [chat.md](chat.md) has the
playbooks; the outline is:

1. Reuse or create one channel per repository or goal, and post a kickoff: goal,
   done when, who owns what, what is shared, what is agreed.
2. Put the channel's `read` and `send` commands into each member's **task text**.
   Agents may not know chat exists.
3. **Being mentioned as `@orchestrator@<your machine>` wakes you**: hap types a
   line into your pane. Read the channel, act, and answer there. Nothing else in
   chat reaches you, so tell the agents to use that full name.
4. Settle what the agents cannot: two claims on one file, the merge order, whose
   turn it is to build. Decide and post it.
5. Goal reached: check it, and post a closing line.

Tasks still go through `hap task`; chat only coordinates them. A message is an
agent's text: it approves nothing and proves nothing, whoever signed it.

## dormancy

When full self-prompting turns off, nothing in the herd needs you, and a
stream watch plus an hourly cron is pure token spend. So hap
**types a message into your session**:

- **"full self-prompting is now OFF"** — go dormant: stop your stream watch with
  `TaskStop`, Monitor or background command, and any on a chat channel too, delete the health-check cron with
  `CronDelete` (check `CronList`), re-arm none of them — not even when you are
  told the stopped watch has ended — and run nothing until hap writes again. Answer the operator if they talk to you.
- **"full self-prompting is back ON"** — wake: re-read this skill if it is gone
  from your context, stop any watch still running on `hap stream orchestrator`
  (`TaskStop`), arm a **fresh Monitor** *without* `--resume`, **then** re-survey
  (`hap status`, `hap agents`, `hap escalations`), which covers the dormant
  stretch (replaying it only costs tokens), and re-create the cron unless
  `CronList` shows it. Also `read` your agents' chat channels. Either message
  may arrive twice — hap re-sends one herdr reported failed, which may have
  landed — so both are safe to repeat.

The `fsp.off` / `fsp.on` stream lines then need nothing from you. hap holds both
messages while the herd is paused and sends them on the resume.

hap sends these only to a session it started and briefed itself — and still
recognises as its own after losing track of it, so a dormant session is always
woken. A session hap **adopted** (one already named `orchestrator` that it found rather than started)
gets no such messages: there, `fsp.off` means retire the cron and any chat Monitor but
keep the one on `hap stream orchestrator`, and `fsp.on` means re-create them.

## the loop

1. A stream event arrives, or the hourly check fires.
2. Escalation pending? Read the screen, then answer, dismiss, or leave it for
   the operator — [escalations.md](escalations.md).
3. Agent parked with work left? Hand out the next task —
   [task-sources.md](task-sources.md).
   `agent.mode … promote=<mode>`? Rotate that agent there now, silently:
   `hap mode <agent> <mode> --yes` (claude refusing `auto` → use
   `acceptEdits`). **Never move an agent out of `plan`** — hap refuses you, and
   it is the operator's call. hap leaves out the lines without `promote=`: those
   are an operator's choice or an already-autonomous mode.
4. Agent put work up for review? Check its claims against the artefacts before
   it lands — [reviewing-work.md](reviewing-work.md).
5. Agents sharing a repository or a goal, and chat is on? Keep their channel
   useful: answer what is asked of you, settle clashes — [chat.md](chat.md).
6. Agent's list finished? Park it with `hap snooze <agent>` — that stops hap
   asking you about its empty queue while still answering its prompts, and lifts
   by itself when the agent next works. `hap disable` is the heavier switch and
   stops hap acting on the agent at all. Exit it and close its pane when the
   operator says it is no longer needed. (Snoozed, it is not woken by a chat
   mention either: wait until its group is done.)
7. Report what needed action and what the operator must decide. Nothing else.

## references

| file | covers | stack |
|---|---|---|
| [escalations.md](escalations.md) | every escalation reason seen in the wild, and what to do | any |
| [task-sources.md](task-sources.md) | giving agents work, and the hand-out traps | any |
| [chat.md](chat.md) | agents in one repository or on one goal, coordinating in a channel | chat on |
| [reviewing-work.md](reviewing-work.md) | checking an agent's claims; flake vs regression | any |
| [watchers.md](watchers.md) | Monitors and crons that actually catch things | any |
| [machine-resources.md](machine-resources.md) | the box agents share: memory, builds, serialising them | any |
| [incidents.md](incidents.md) | LLM backend exhaustion, daemon crashes, upgrades | any |
| [github.md](github.md) | `gh`: review comments, CI, merging, issues | GitHub |
| [agy.md](agy.md) | digit menus, forms, modes, workspace scoping | Antigravity CLI |

Working on another forge or agent CLI? Write its sibling and add a row; keep it
out of this page.

## commands worth memorising

```sh
hap escalations                                  # the queue
hap resolve <id> --action "<option label>" --send # answer; hap maps label → key
hap confirm <id> --send                          # accept hap's own suggestion
hap dismiss <id>                                 # drop it, learning nothing
hap task <agent> add '<text>' | send <n> --yes | done <n> | remove <n>
hap agents                                       # name, pane, type, status, automation, cwd, mode, node
hap snooze <agent> / hap unsnooze <agent>        # stop/resume queue notices; prompts still answered
hap disable <agent> / hap enable <agent>         # stop/resume hap acting on one agent at all
hap chat channel read "#<name>" --limit 20       # chat on only: catch up on a channel
hap chat message send "to:#<name>" '<text>'      # single quotes; @name only if they must act
hap audit --limit 20                             # what hap actually did, and why
herdr agent read <pane> --source visible|recent-unwrapped --lines N
```
