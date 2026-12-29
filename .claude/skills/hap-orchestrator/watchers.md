# watchers — and why you want almost none

## the stream already tells you

`hap stream orchestrator` reports every hap event: escalations raised and
answered, task items handed out and completed, task sources added, config
changes, pause and FSP toggles, daemon restarts. **An agent changing state is a
stream event.** So is the thing you were about to poll for.

A watcher built on top of that is pure duplication. It costs memory, it competes
with the stream, and — the part that bites — **it dies silently under memory
pressure**, so you carry on believing you are watching something you are not.
Seven died unnoticed in a single session while builds ran.

**Never** do these:

```sh
herdr agent wait <pane> ...                        # the stream says it
while ...; do hap agents | grep <name>; sleep; done # the stream says it
while ...; do hap escalations; sleep; done          # the stream says it
```

## the two that are always on

### the stream watch

**Exactly one watch on `hap stream orchestrator`**, in one of two forms. Neither is
better in all cases, so you switch as the herd gets busy or quiet:

| | Monitor | background command |
|---|---|---|
| start it with | the Monitor tool, longest timeout your host allows | the Bash tool, `run_in_background` |
| command | `hap stream orchestrator --quiet --resume <seq>` | `hap stream orchestrator --quiet --once --resume <seq>` |
| wakes you | for each line, and when it expires | once, when it exits after an event |
| costs | a re-arm every 30 minutes (Claude Code's cap) | a read and a restart per event |
| best when | busy | quiet |

1. **Start with the Monitor.** At first setup and after a wake: without `--resume`,
   and survey the herd only once it is up, so nothing falls between the two. After
   a compaction or a session restart: `--resume last`.
2. **Monitor → background:** it ran its full time without printing a line. If it
   did print events, arm the Monitor again.
3. **Background → Monitor:** it returned 3 times within 60 minutes. hap counts for
   you: the last line of its output names the next watch.

   ```
   # next resume=78 events_last_hour=5 watch=monitor
   ```

   Handle the events first, then start what `watch=` names from the `resume=` seq.
   Exit code 3, or your host stopping it, means no event arrived: start it again.
   Exit code 1 means it could not read the event log, or the log was replaced under
   it: do what the error says and check `hap status` first.
4. **One at a time.** Stop the old one before you start the other.

A host that cannot wake you when a background command exits: Monitor only.

**Which `--resume`.** `--resume N`, the last seq you handled: it replays what came
after N and tells hap that everything up to N is handled. `--resume last` continues
after the last seq you told hap, for when you have none: the watch printed nothing,
or your context was compacted. After a watch that did print, it would print those
events again. Restart the watch after any daemon upgrade, so it runs the new binary.

**No shell filter behind it.** `grep` and `awk` hold lines back in a pipe, and a
held-back event looks exactly like a quiet herd: a Monitor once expired "with no
events" six minutes after one had arrived. hap filters itself: `--quiet` drops the
opening line, and `agent.mode` lines without `promote=` are left out already. Do
not put `--kinds` on this watch: it replaces that default, and an event it leaves
out (`pause.on`, `daemon.started`, a `promote=`) counts as handled once you resume.

`# gap` and `# reset` mean events really were lost — re-survey the herd from
scratch. Events you authored print nothing at all, so every line is something
you have not done yourself. Speak up for real events only — `escalation`, `task.*`, `task_source.*`, `daemon.started`,
and gap/reset. `agent.mode … promote=<mode>` is acted on, not reported: run
`hap mode <agent> <mode> --yes` (see the loop in SKILL.md).

### the hourly health check

**An hourly health check**, as a cron: `hap status` and `hap agents`; if paused,
only watch; start a dead daemon with `hap daemon --ensure`; read the screen of
anything stuck and unblock it; `read` your agents' chat channels; report only if something needed action.
It matters whichever watch you use: the stream reports what hap sees, not a CI job
that failed while its agent still waits for it.

It also checks that **exactly one stream watch is running**, from your host's own
list of tasks: only a watch listed there can wake you. None: start one from the last
seq you handled. Two: stop one. (`pgrep -af '[h]ap stream orchestrator'` also shows
the operator's own and leftovers of a dead session, so it proves nothing.)

**A chat channel needs none.** When a message names you in full,
`@orchestrator@<your machine>`, hap types a line into your pane. Arm one on
`hap chat channel stream` only to see every message, or while waking is off —
[chat.md](chat.md).

Both go away while full self-prompting is off: hap messages you to stop the
watch and delete the cron, then messages you again to re-arm both when the mode
returns. See [dormancy](SKILL.md#dormancy).

That is the standing set. Adding anything else is the exception, not the routine.

## when a watcher is actually justified

Only for something **outside hap**, which therefore emits no stream event — a CI
run on a forge, a release publishing. Even then:

- **Prefer a one-shot check to an armed watcher.** You usually want the answer
  once, at a moment you choose, not a subscription.
- **One watcher per question you would act on.** Anything that fires without
  changing your next move is noise competing with real signals.
- **Do not arm one while a build is running** — that is exactly when it will be
  killed. Take readings by hand until the box is quiet.
- **Retire it the moment it answers**, and whenever its subject is gone. A
  lifecycle watcher on an exited agent emits errors forever.

## traps that made watchers lie

- **Find out which builds actually run before keying a watcher on one.** A
  watcher aimed at a build that does not exist for that ref reports whatever
  unrelated job it happens to match. Some repos run their test workflow on
  proposed changes only, so the default branch has no test build at all and
  "the merge commit's own build" is an empty set. Check first, then key on
  something real — [github.md](github.md) for the `gh` form.

- **A waiting agent looks exactly like a wedged one.** An agent blocked on a
  fifteen-minute build or a CI run is parked with no hap activity, which is the
  same signature as hung. Before acting on a stall alert, check whether the thing
  it waits for is alive. Every stall alert in one session was a false positive,
  and false alerts are how you learn to ignore the real one.

  Two things now narrow this. hap itself withholds hand-outs and queue notices
  from an agent whose pane POSITIVELY shows its own background work — claude,
  codex and agy all paint a count it can read — so those agents no longer drift
  toward a `task_never_started` escalation. And an agent can say so outright:
  `hap wait 20m --reason "cold cargo build"`, run in its own pane before it
  starts the long command. When you hand out work you expect to block, say so
  in the task; when you see `waiting <time>` in `hap agents`, that agent is
  busy on purpose and is not a stall.

- **Scope to your own node.** `hap agents` lists other machines' agents; alerting
  on them is noise you cannot act on. Filter on the node column.

- **Silence is not success.** A check that greps only the happy path stays quiet
  through a crash. Include the failure signatures you would act on.

## the shape, when you do need one

```sh
# poll an EXTERNAL job until terminal, then report which state it reached
for i in $(seq 1 20); do
  s=$(<status command> 2>/dev/null)
  case "$s" in *pending*|*running*|*queued*) sleep 90;; *) echo "$s"; break;; esac
done
```

Bounded, terminal-aware, and gone once it answers. If you find yourself writing
one against `hap`, stop — read the stream instead.
