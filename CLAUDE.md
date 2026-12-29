# CLAUDE.md

Herd Auto Prompter (**hap**): a Go plugin for the herdr terminal multiplexer. It watches every agent pane,
auto-answers when a learned rule is confident, and escalates to the operator (or a local LLM CLI) otherwise.

**How to use this file.** Each rule names the identifier that implements it and the direction it must fail.
The rationale (mechanism, measurements, incident) lives in that identifier's doc comment — read it before
changing anything a rule covers. This file only adds what the code cannot tell you: couplings across files,
**test traps** (why a regression shipped green), and facts verified against external tools. Find guarding
tests with `grep -rn "func Test<Topic>" --include=*_test.go`.

Skills (`.claude/skills/`): `herdr` (drive herdr), `hap` (operate via CLI), `hap-development-local` (link,
rebuild, hot-swap the daemon with `hap daemon --ensure`, live-test). `hap --skill` prints the hap skill.

## Build, test, lint

```sh
bash scripts/check-submodule-gitlink.sh        # submodule must be a gitlink, not a symlink (#265)
bash scripts/setup-native.sh                   # one-time native deps (llama.cpp, FAISS)
go build -tags "vectors cpu" ./...             # both tags always, or it fails to link
go test -tags "vectors cpu" ./... -count=1     # what CI runs; run before every Go commit
gofmt -l . | grep -v submodule && go vet -tags "vectors cpu" ./...
golangci-lint run --build-tags "vectors,cpu"
```

- Real-model embedder test needs `models/all-minilm-l6-v2-q8_0.gguf` (or `HAP_TEST_EMBED_MODEL`).
- Golden fixtures: `UPDATE_GOLDEN=1 go test ./internal/classify/`, then review the diff.
- **Loaded machine: export `HAP_TEST_TIMEOUT_SCALE` (CI uses 4) or cap `-p`** — `testutil.Scale` counts
  cores, not load; that is #431's "different test fails each run".
- Profiling: `HAP_PROFILE_DIR=<dir> [HAP_PROFILE_SECONDS=60] hap daemon --restart` (`internal/profiling`).
- Pipeline smoke: `go build -o /tmp/e2e ./e2e_harness && /tmp/e2e <short-dir> <hap-bin> <config-dir> <state-dir>`.

### Integration suite (real herdr + agents)

`test/integration/`, build tag `integration`; cases skip when a dependency is absent. **Run once after any
feature, before the PR** — the unit suite fakes herdr.

```sh
go test -tags integration ./test/integration/ -v                                   # inside herdr, or HERDR_BIN_PATH
HAP_ITEST_CLAUDE=1 go test -tags integration ./test/integration/ -v -timeout 20m   # also HAP_ITEST_CODEX / HAP_ITEST_AGY
go test -tags "integration vectors cpu" ./test/integration/ -v                     # + real-model semantic case
```

Traps:
- A test asserting a CONFIRM runs its own daemon via `testDaemon.App`; an `App` without `DaemonInfo` reads as
  "no daemon". Never point one at the operator's live store (under turso it pushes to their cloud DB).
- A suite daemon has an empty state but the REAL herdr: give it `onePane` (`newTestDaemon` does), never the plain
  adapter, and name the pane in every task source. One without both typed its task into the operator's orchestrator.
- A scratch pane the daemon classifies must SCROLL (`fillViewportSh`): `--source recent` is empty for a pane
  that fits on screen.
- Wait for content (`waitForPaneText`), never sleep.
- The operator's own daemon watches scratch panes too: agy cases `quietOperatorDaemon`; a front end needs a
  published roster (`publishLiveRoster`).
- `TestRealShiftTabKeyNameIsStillBroken` is a version-gated tripwire. `TestRealClaudeConsult` needs a path
  outside claude's auto-approved dirs. Mode-cycle cases are the only check that the Shift+Tab encoding and
  the mode-indicator labels still work.

## Commits, branches, changelog, release

- Format `#<issue> <type>: <subject>` (Conventional Commit; `#0` if no issue). Types `feat fix docs test
  refactor chore`; breaking `feat!:`. Hooks must run — no `--no-verify`.
- Never commit to `main`. Non-trivial work: `git-worktree` skill (`worktree-agent-noN` beside the repo);
  remove it and delete the branch (local + origin) after merge. If others may be working in the tree, stage
  only your own changes and move to a fresh worktree.
- **Changelog is MANDATORY, as a fragment, never an edit to `CHANGELOG.md`, never a version number:**
  ```sh
  cat > changelog.d/$(git branch --show-current | tr / -).md <<'EOF'
  - Fixed the thing that used to happen
  EOF
  ```
  Flat verb-first one-liners, what it means for the reader; mark **Breaking.** Auto-release assembles them.
  For minor/major, run `bash scripts/assemble-changelog.sh X.Y.0` in the same PR (release refuses to tag
  otherwise).
- **Release** (`.github/workflows/auto-release.yml`): `version` in `herdr-plugin.toml` TRAILS releases.
  Patch: just merge — never bump by hand. Minor/major: set `version` inside the feature PR.
  - Never put `[skip ci]`-family keywords in a squash-merge message that should release (suppresses the
    tag build). Keep `[skip release]` out of ordinary merges.
  - Release build failed after tagging → re-run `release.yml`, never auto-release.
  - Tagged manifest version must equal the tag; verify with `gh release view vX.Y.Z` (3 binaries, 3
    tarballs, model, SHA256SUMS). Never edit `internal/buildinfo.Version`. Bump `min_herdr_version` only
    when adopting new herdr APIs.

## Architecture rules

### Boundaries
- `internal/domain` stays pure (`TestDomainPurity`); side effects behind `internal/ports`.
- Optional capabilities are optional port interfaces, type-asserted at the call site — don't grow `HerdrPort`.
  **Test trap:** the daemon suite's `failingStore` embeds `ports.StorePort`, so a capability not forwarded
  there is silently off suite-wide.
- Daemon path never panics; errors → escalate + audit + log, under `logging.Guard`.
- Safety controls (kill switch, never-auto, rate guard, retry ceiling) re-gate LLM and learned answers
  alike. New destructive shapes → `internal/domain/testdata/irreversible_corpus.txt`.
- Nothing that shells out repeatedly runs on the select loop (pattern: `consultLLM` / `llmResults`).
- Egress: only `internal/updatecheck`, the `github_gist` backend, the `turso` engine, the `libsql` engine
  (HTTP only in `internal/store/libsql/hrana.go`) and chat between machines (Pion only in
  `internal/chatmesh/webrtc/webrtc.go`), all opt-in. `internal/privacy` enforces by import path.
  The gist adapter must keep `github.WithURLs` / `github.WithTimeout`.

### Config surface
- Every config.toml writer is a `hap config` subcommand; every key is reachable from the CLI (scalars in
  `frontend.ConfigFields`, list/map sections via `configListCommands`; both registry tests also fail on
  stale entries). Moved spellings print their note on **stderr** (stdout is parsed).
- List editors: every `[[task_sources]]` field has a `set` key; removal compares the WHOLE entry; inserts
  respect `config.CaptureDelay`'s first-match order; a new task source is always APPENDED (its index is a
  public selector) — in both `AddTaskSource` and `addTaskSourceIfAbsent`. `hap config env` never prints values.

### Front end decides, daemon does
Anything reaching a live pane or a node-local identifier is queued to `agent_actions` for the owning node
(`daemon.executeAgentAction`). Generated-task confirms are queued unconditionally
(`queueGeneratedTaskConfirm`); pane access is received via `ports.TaskSendHost`. Keep `ConfirmGeneratedTask`
/ `AcceptGeneratedTask` separate (`automated` skips `ResolveEscalation` + `InsertCorrection`);
`CorrectionID` stays 0 on queued rows; `side_effect` is marked inside `Send`. `refuseIfAgentBusy` must keep
`domain.SuggestionStaleMarker` (the TUI's offer keys on it). Orchestrator-authored actions
(`domain.OrchestratorAuthor`) are screened (`daemon.actionScreen`) and refused while paused.
**Test trap:** `internal/daemon` cannot import `internal/frontend`, so daemon tests drive a FAKE seam; the
real confirm is proven only in `internal/frontend`, and TUI/CLI suites must drain through the real confirm.

### Multi-tab forms and auto-accept (`internal/daemon/autoaccept.go`)
- A swept form's baseline is an AGGREGATE (`AggregateMCQFrames`); never compare it to one frame — compare
  frame-wise (`mcqFormHeldStill`). Its four gates refuse as `heldStillUnevaluable`, never `heldStillNo`.
  **Test trap:** `internal/domain/testdata/mcq_preview_*.txt` is the only preview-layout fixture.
- An aggregate's HEAD is load-bearing: its own budget (`aggregateMaxRunes`, `excerptBudget`); the gate is a
  strict parse. **Test trap:** `seedAgedSweptEscalation` used to skip truncation.
- Option labels: `trimPreviewColumn`, `wrappedOptionLabel`.
- Checkbox tabs: `checked ⊆ chosen` enforced at DELIVERY in three places (`domain.CheckedOutside` in
  `reverifyMultiSelect`, `frontend.verifyTabBaseline`, `mcqdeliver.toggleTab`), never at capture.
- `claimBlockedBy` is the complete last look before a claim. Content-safety refusals are `errOutboundRefused`
  (not a delivery fault, no retry budget). Failed reverts retry every tick (`retryAutoAcceptRevert`).
  `notePending` logs each refusal once per (row, reason), placed after `stillEligible` is set.

### Full self-prompting (FSP)
- FSP may widen the YES side of Guard 3, never the NO side: `mcqSalientHeldStill`, `unstructuredHeldStill`
  decline to `heldStillUnevaluable`. The option set alone is never sufficient identity;
  `domain.LiveMCQMatchesSalient` must mask both sides.
- `@noop` under FSP is retired (`ReasonAutoDismissNoop`), still honouring kill switch / disable / pause.
- `honour_limits = false` makes `[limits]` inert as one CLAUSE per gate (`domain.RateLimits.Inert`;
  `limitsInert` / `limitsInertFor`), never an early return — `sweepAllowed`, `autoAcceptAgentSuppressed`,
  `eligibleIdleAgents` share the disable/kill checks. Test these guards directly.
- A busy pane is `domain.ReasonPaneBusy`, never `ReasonRateLimited`. `fspCeilingReached` ignores `Paused` and
  only reads deliverable rows; `continue`, not `break`, after a stand-down. The stand-down latches in memory
  first and writes config off the loop. `autoAcceptNeedsFinalize` is a map id→was-FSP.
- Generated tasks are screened on the RENDERED prompt, and again inside the seam via its `screen` callback.
  **Test trap:** only a `frontend` test proves the real seam calls it.
- Every status check on the generated-task path must allow the daemon-owned row (the early
  `audit.Status != "escalated"` check included). **Test trap:** shipped green on a fake seam.
- Every generated-task hand-out gets a ledger row (`recordTaskReservation`), operator's included.
- Orchestrator (`daemon/orchestrator.go`): filtered at EVERY ingest point (`isOrchestrator` /
  `withoutOrchestrator`); identity is `<state>/orchestrator.json`,
  never the name, and other machines read it from `nodes.orchestrator_pane`; created only fail-closed
  (`domain.OrchestratorLaunch`, `orchestratorPermitted`).
- Orchestrator stream (`cli.streamOrchestrator`): `domain.StreamFilter` and the self-author check act at the PRINT step only
  (cursor, gap and `settled` count the raw batch). A position is recorded on START (`Acknowledge`), never on print, and only
  by a run authored `orchestrator`; a `# reset` records the head only when nothing is recorded. `--once` counts returns, not events. The switching rule is said in the brief, both dormancy
  messages and `watchers.md`; the threshold is `domain.NextStreamWatch`.
- A generated task may not name another agent (`domain.StripForeignAgentGeneratedLines`, node-local
  `AgentNames`, all-dropped branch above `declined`).

### Queue notices, snooze, wait, operator presence
- Only queue notices (`domain.LatchedPerParkedEpisode`) may be withheld, through `daemon.queueNoticeWithheld`.
  The cooldown and background-work evidence apply to `no_task_source` ALONE (`noticeCooldownApplies`); the
  cooldown is not pruned in `noteIdleAgents`' new-episode block. **Test trap:** drive the re-park, not just
  the working flip.
- `domain.BackgroundWorkRunning` may only WITHHOLD; read from memory (`backgroundWorkFor`), never a
  per-row shell-out. Don't move it into `internal/classify`.
- `hap wait` (`domain.AgentWait`) is lifted by the CLOCK, not by working; expiry is read, never written;
  payload carries a duration. `hap snooze` is separate from `disabled`; it gates only `queueNoticeWithheld`,
  `eligibleIdleAgents` and the `ActionGenerateTask` arm, and must not touch
  `WithAgentAutomation`, `deliverreply.go`, `autoaccept.go`, or `generatedtask.go`'s barrier; it clears via
  `ClearAgentSnoozeIfSet`.
- `domain.OperatorTyping`: `known == false` is common and withholds nothing. Asked in `generateTask` ABOVE
  `HasPendingLLMConsult` (no stranded `llm_requests` row); auto-accept asks in
  `claimBlockedBy`, not `autoAcceptDeliver`. codex answers unknown on purpose.
- Orchestrator replies get the prose screen (`deliverReplyScreen`). Refused queued actions escalate
  (`escalateRefusedAction`) after resolving `a.Target`.

### Task sources and hand-outs
- `enable_auto_send_task_when_idle` skips learning gates, never safety ones (`domain.Decide`).
- A hand-out is confirmed only by a `working` transition (`task_reservations`, `reclaimStrandedTasks`); one
  unconfirmed hand-out per agent (`agentsAwaitingHandout`). `staleHandoutTTL` is asked before
  `BackgroundWorkRunning`. **Test trap:** only the reservation ID and the second send discriminate.
- A pending escalation never benches an agent from the idle poll; don't key on the audit `Trigger`.
- An empty per-source `provider` is the inheritance and must never be materialized (`normalizeTaskSources`
  runs on Load AND Save). The top-level provider IS pinned in `Load` before the decode.
  **Test trap:** file-backed fixtures declare it (`localFSApp` / `localFSCfg`); `testApp` stays on the default.
- A locator is never a file outside `internal/taskstore/local`: mutate via the store
  (`frontend.mutateList` / `mutateTask`, `daemon.mutateTaskList`). Compare locators (`isBootstrapList`),
  canonicalized only by `tasklocator.Canonical`. Guard: `TestOnlyTheLocalBackendTouchesATaskListAsAFile`;
  remote-path tests belong in `remote_confirm_test.go`.
- A task list is never created blank (`newListHeader`, `ports.EnsureCreator`, `gist.Store.put` →
  `ErrBlankContent`): GitHub answers 422 `missing_field` on `files`. **Test trap:** `fakeGist` must keep
  emulating that 422.

### Store, nodes, sync
- Node-owned rows carry `node_id`; every operational statement filters `node_id = self`
  (`TestEveryNodeOwnedStatementIsNodeScoped`, by AST — SQL must be a literal at the call site, not a const or
  struct field). Store suite runs under `HAP_STORE_TEST_MODE=sqlite|proxy|turso|libsql|libsql_replica`.
  Turso two-node tests need `tursodb` on PATH; `HAP_TURSO_TEST_URL`/`_TOKEN` and `HAP_LIBSQL_TEST_URL`/`_TOKEN`
  target real servers.
- `signatures`, `signature_embeddings`, `signature_snapshots`, `decisions` are fleet-wide — **never add a
  `node_id`**. `embedder.ModelIDFor` is the fleet identity; anything comparing a row's model must use it.
- `store.importer.copyAll` is the ONE copier between engines. `migrateNodeScoped` / `migrateExplicitID` mirror
  `nodescope_test.go` (`TestMigrateScopeListsMatchTheGuard`); every table is copied or listed in
  `migrateNotCopied`. Source node selects, destination node stamps.
- A copy INTO a shared store finds rows already there by CONTENT (`importIdentity`: columns nothing rewrites),
  never by id, and derives new ids from the rows (`store.importIDs`), not the clock, so old kill events and
  decisions stay older than the fleet's. libsql imports go
  through the REPLICA (`importIntoReplica`, `migrateIntoReplica`), never straight to the server — sqld kills a
  transaction at ~5s (`TRANSACTION_TIMEOUT`). `legacy_imports` stays the last row copied, so the server having
  it means it has everything. A repeat of a RECORDED copy is a top-up (`importer.since`): a row missing over
  there was deleted there. Imported rules are restamped with their own time (`ImportRows`, which also exempts them from the clock floor while the upload waits), or they beat a
  peer's newer unpushed edit. A rule the fleet deleted is left out WITH its decisions (`DeletedRules`), except
  under `--force`. **Test trap:** hranafake has no such limit and no size limit; run
  `TestLiveImportOnAScratchServer` against a disposable sqld (`HAP_LIBSQL_SCRATCH_URL`).
- libsql replica (`internal/store/libsqlreplica`): never a TEMP table in server SQL (sqld refuses it — add
  such shapes to `hranafake.sqldRefuses`; run `TestLiveSyncStatementShapes` after changing sync SQL); a
  replay never uses INSERT OR REPLACE; tables prefixed `hap_` stay local; push-wins columns are covered by
  `TestPushWinsCoversEveryEscalationTransition`. Server errors keep `domain.LibSQLServerErrorPrefix`.
- Schema DDL on a shared DB only under the lease (`turso.PrepareSharedSchema`); a definitive loss latches.
  **Test trap:** `schema_lease_test.go` skips without `tursodb` (and no CI job installs it); use the fake
  `SchemaSyncer` (`schema_lease_latch_test.go`).
- Until its store is served a daemon on a shared engine is STARTING: `startupReporter` (cmd/hap) owns the health
  record (`daemonhealth.Health.Startup`), and only the daemon's first own heartbeat clears it. Whoever waits for
  "healthy" must see `Startup == nil` (`awaitDaemonHealth`); whoever hits the closed socket gets
  `sqlbridge.StartingError`, never "start the daemon". Monitoring stays behind the seed on purpose. A seed reads the
  clocks after every table. **Test trap:** a server next door hides round trips — count them
  (`TestASeedOverAFarServerAsksLittleAndReportsItsProgress`).
- `database.sync_paused` is read LIVE and gates server round trips only — shutdown push included, local
  checkpoint not; `checkFleetSyncWedged` refuses while paused; unpausing pushes.
- A periodic write must be CONDITIONAL (each write arms the 2s turso push): `rosterRowUnchanged` MIRRORS
  `upsertRosterRow` field for field; read-only transactions report no write (`txWrote`). `domain.NodeHeartbeat`
  is bounded above by `daemon.actionStaleAfter`.
- A wedged sync restarts with `--restart`, never `--ensure` (`checkFleetSyncWedged`), only for process-local
  faults (`domain.SyncFailureProcessLocal`).
- Retention (`PruneAgedRows`): `audit_log` and `decisions` are never swept; roster rows only with a tombstone.
  A decision row leaves only WITH its rule (`deleteSignatureCascade`, shared by the operator's delete and
  the expiry sweep — a leftover row is resurrected as a rule by the #175 backfill).
  **Test trap:** `kill_events` survivors are per SCOPE — seed non-global rows.
- The ONE cross-node delete is `store.PruneOfflineNode` (`hap nodes prune`): deliberate, operator-run, freshness
  re-checked inside its transaction, disabled agents' names kept (a returning node must not get them back enabled).
- Front ends poll a change token (`Store.Revision`, `frontend.App.ChangeKey`), one poll in flight. Config
  never enters the database; front ends draw ids from the daemon with no local fallback.

### Chat (`hap chat`, `[chat]`)
- Message bodies live in `<state>/chat.db` (`internal/chatlog`), never in the main store: the libsql replica
  copies every table there to the server. Only `chat_channels` is in the store — fleet-wide, no `node_id`, and
  listed by hand in `Store.SchemaCurrent` or an existing fleet never creates it.
- A sender comes from `App.ChatSelf` (pane id → fresh roster), never from an argument; a pane nobody can vouch
  for is refused, never signed `operator`. The orchestrator is `App.InOrchestratorPane`, never `App.Author`
  (HAP_ACTOR sets that anywhere). The limit: a process that strips ALL of herdr's environment reads as the
  operator — agents run as the same user, so this is identification, not a security boundary.
- A body is untrusted: `domain.CleanChatBody` on every write AND arrival; `ChatMessage.Text` indents
  continuation lines, and `Line` escapes backslashes, so a body cannot forge a message. A rune that shows
  nothing on a terminal is dropped (`unprintable`): a model would still read it.
- A mention wakes the orchestrator too, by its FULL name only (`ChatMentions.Full`): the one exception to hap ignoring
  it, so both `processChat` callers pass the UNFILTERED listing. Its gates are `orchestratorChatHeld` instead of
  disabled, snoozed and the rate counter (no event of its is ingested, so none would ever lift); its screen proof is the
  brief's. Its wakes are keyed by NAME (`chatKey`, and `ChatRead`), since hap replaces its session; ones made
  before hap adopted the session move there on sight (`adoptWakes`). `chatOrchestratorHourly` is what ends a
  mention loop, in place of the rate counter.
  Its playbook is `.claude/skills/hap-orchestrator/chat.md`.
- Machine-local SQLite files open through `internal/localdb`.
- Mention wake (`daemon/chat.go`): the pane gets `domain.ChatWakeLine` only, never the body, and the sender in it
  is reduced to name characters (another machine wrote it). Each message is searched ONCE (`RecordScan` moves
  the cursor with the wakes in one transaction), so `processChat` takes the WHOLE listing, never the sweep's
  `rest`; `ClaimWakes` runs before the send. Gates are asked in `chatWakeHeld` / `chatComposerRefusal`, both
  before queueing and in the executor. This path skips the classifier pipeline, so it asks the classifier itself.
  A nudge (one per message posted) looks at wakes only when it found a NEW one; the sweep looks at all — shelling
  out per message is what the loop must not do. `chat channel read` keeps what it showed from waking its reader
  (`MarkRead`); `stream` does not, because a line printed into a background process proves nobody read it.
  An agent with an auto-send claim or an unconfirmed hand-out is held: `working` is what confirms a hand-out.
- The TUI's Chat tab (`internal/tui/chat.go`, `frontend/chatwatch.go`) only reads, and never through `ChatRead` /
  `ChatFollow`: those join the pane's agent and settle its mentions. It has its own poll: `ChangeKey` leaves
  chat.db out on purpose (a message would cost a full refresh), and following must not end with the idle
  backoff. Its state is on `Model`, not in `refreshMsg`, which a failed refresh replaces. Every row of a body is
  indented, wrapped rows included (`chatLines`).
- Between machines (`internal/chatmesh`, own goroutine, off the select loop): the outbox row (`deliveries` in
  chat.db) goes only when the PEER confirms it stored the message; everything else — `chat_held`, a new
  connection — is another copy, deduped by id. The lower node id offers; an answer counts only for the session it
  names (never compare two machines' clocks). `chat_signals`' payload is ONE column because the replica merges
  per column. Bodies enter the shared store only as `chat_held` rows, and not at all with `offline_hold_days = 0`.
  Everything that arrives, on either path, goes through `domain.ChatFromPeer`; the sender's node is the
  connection's or the row's `from_node`, never the message's claim. That is as far as identity goes: the shared
  database is the trust boundary (a writer of it can pose as any node), and `HeldChat` takes rows only from a
  node with chat on. In `chat_signals` / `chat_held` `node_id` is the RECIPIENT, who deletes what it took — the
  other cross-node delete beside `PruneOfflineNode`; guarded by `chatPeerStatements`, not by naming `node_id`.
- What the mesh costs the shared database is bounded on purpose: a connection resets `failures` only once it
  CONFIRMED something (`lose`), and looks for an answer get rarer (`nextPull`). One peer's error never ends the
  pass (`work` joins them).
- No TURN channels (`noChannels` in webrtc.go): some relays expire one before Pion renews it, which cut every relayed
  connection at 4m35s. The side that owns the relay address needs the fix. **Test trap:** a relay that keeps channels
  for the standard ten minutes hides it; `HAP_TEST_TURN_HOLD=6m` with `TestLiveServers` shows it on a real one.
- `config.ChatEgressNotice` lists everything chat sends off the machine; a new thing it sends goes there too.
- `chatSettings` asks the PROCESS (`Options.FleetSync`) whether the database is shared, not the config: a new
  engine applies on restart. `chat.turn_*` is refused by `setChatTurn` without one (`config.ChatRemoteError`),
  but never by `Load` — a stored relay must not stop a switch back to sqlite.
  Live proof, against a DISPOSABLE server only: `TestRealChatBetweenTwoMachines` (`HAP_LIBSQL_SCRATCH_URL`) and
  `TestLiveServers` (`HAP_TEST_TURN_URL`/`_USERNAME`/`_PASSWORD`). Both ends share a host there: to prove NAT and
  the relay, run the two daemons in containers on separate networks, with UDP dropped for the relay.

### agy
herdr 0.9.5 reports agy's shell approval, question form and trust prompt `blocked`, its file prompts and
everything else idle/done; forms are parsed structurally (`internal/domain/agy.go`,
`docs/designer/agy-support.md` §13 for agy 1.5).
- Every footer check counts up from the status bar: a segment `agyModelSegmentRE` rejects (a new mode
  prefix, effort, or `· N …(s)` suffix) breaks every form AND idle at once. agy 1.5's tray (task and
  subagent rows framed by a rule under the composer) goes through `agyDropTray`; a `Blocked ·` subagent
  row is never dropped, and its screen is held (`AgyHeldSubagent`). Never send ctrl+k / alt+j / shift+k:
  ctrl+k on a subagent approval card APPROVES it unseen.
- A reply to an agy form is KEYS (agy commits on the digit alone; a trailing Enter answers the next screen).
  Every send path must ask `domain.AgyFormSituation` and route to `mcqdeliver.Agy` — today `daemon.act`
  (ahead of the action-review rewrite), the LLM promotion in `handleLLMOutcome`, and `deliver.Deliver`.
  Every verified answer must `recaptureAfterAgyAnswer`, or the form stalls after question 1.
- Anything else typed into agy needs `domain.AgyComposerReady` — asked by `deliverAutonomousClaimed`, the LLM
  promotion, `deliver.Deliver`, `refuseIfAgentBusy`, `requireIdleForHandout`, `actionTaskSendHost.Send`.
  A new hand-out path must ask it too.
  **Test trap:** `fakeHerdr` has no `SendToAgent`, so the proof lives at call sites.
- Never set `MCQKind`/`AnswerCount` on an agy situation.

### Folder-trust prompts (`domain.FolderTrustPrompt`: Claude's dialog, agy's prompt)
hap never answers one: `domain.Decide` vetoes it as `ReasonFolderTrust` (no suggestion, rationale =
`Summary`, folder from the screen else `daemon.knownCwd` — no herdr call), and `daemon.act`, the LLM
promotion, `startRerank` and `refuseOrchestratorFolderTrust` refuse it again; all ask
`FolderTrustSituation`/`FolderTrustStanding`, so a new agent's prompt is added THERE. Neither has digits:
Claude's goes through `mcqdeliver.ClaudeFolderTrust` (`deliver.Deliver`'s `deliverFolderTrust`), agy's
through `mcqdeliver.Agy`'s caret walk. Identity compares the folder only when BOTH captures show it (the
consuming read often starts below the header). Every path that TYPES into a pane asks `composerRefusal`
(Claude dialog + operator draft on one read; agy is covered by `agyComposerRefusal`);
`herdr.CLI.paneShowsStandingForm` keeps the retry Enter off Claude's. The classifier accepts both at
blocked AND idle/done — idle must never be the verdict. A config-gated auto-trust was declined: Claude
already inherits trust from a trusted ancestor folder.

### Claude session-name sync (`[agents] sync_claude_session_name`)
Read only from a proven composer; absence is UNKNOWN. Quiescence is asked in `applyClaudeSession` and again
live in `pushSessionRename` — not a third time. `NormalizeAgentName` and `SuffixedAgentName` must stay fixed
points. **Test traps:** push cases must satisfy `parkedAndSettled` (pin the listing AND backdate
`d.idleSince`); flip tests expose the composer only through `--source visible`.

### Semantic matching and the re-ranking judge
- Matching degrades, never blocks: vector → BM25 → exact hash. `signature_embeddings` is the source of truth;
  the bleve index is a disk-backed cache.
- Short pane-tail salients are never embedded on either side (`domain.EmbeddableSalient`); structured
  salients are exempt. If existing semantic tests need a lowered floor, the scope is wrong.
- Chrome stripping (`domain.StripClaudeChrome`, `domain.StripCodexComposer`) only deletes positively
  identified, line-anchored lines; never widen the `❯` filter to the bare glyph.
- The judge (`llm.reranking_command`) may only NARROW cosine's set and never runs on the select loop
  (`rerankPlan` → `handleRerankOutcome`). `startRerank` asks the kill switch itself (it runs before
  `Decide`). Candidates are accept-filtered before the judge sees them (`remapAllowed` /
  `ApprovalRemapCompatible`). An empty verdict is terminal (`MatchRerankVeto`); a failure is
  not a veto. Invalidation bumps unconditionally (`invalidateRerank`, `commitRerankVerdict`). If existing
  semantic tests need edited expectations, the gating is wrong.

### Rule aging (`domain.ConfidenceDecay`, `daemon/ruleexpiry.go`)
- Aging is applied in `domain.LiveConfidence` ONLY, so the gate and every view age a rule identically. It may
  only LOWER the score: it never feeds `VarianceGuardTripped` and never changes `Mode`. `domain.Confidence`
  stays raw, and `applyCorrection`'s graduation gate reads it on purpose (the rule was just renewed).
- `DecayAnchor` moves only through `domain.RestartDecay` — a processed correction, a streak RAISE, a reset.
  Never a lower, an LLM answer, an auto-accept or the rule firing. Zero is UNKNOWN (ages and expires
  nothing): `UpsertSignature` never blanks a known anchor, and only `StampDecayAnchors` starts such a
  clock, at "now" — back-dating it would age out a whole rule set on upgrade day. The newest operator
  DECISION floors it (`domain.EffectiveDecayAnchor`): an older-build node records a confirmation but
  never writes the column. **Test trap:** to age a rule, back-date its operator decisions too
  (`seedAutonomousAt`), not just the anchor.
- A rule under its threshold ONLY because it aged (`ConfidenceResult.AgedOutOf`) escalates to the
  operator even with an LLM configured — a consult cannot renew it, and it would drain to deletion
  unseen. A contested rule keeps the consult.
- Removal waits on the OBSERVED `ZeroSince`, never a computed instant (`ConfidenceDecay.RemovalDue`), so
  never on the sweep that first sees a rule at zero. Stamps exist only while aging AND removal are on;
  otherwise the sweep clears them (`ClearZeroSinceStamps`) — which is why it runs with aging off. `expireStaleRules` must tell an unreadable history
  from an empty one (`expiryHistories`: empty scores 0, and 0 is what it deletes on).
  `DeleteStaleSignature` re-checks anchor and stamp inside its transaction.
- `signatures` is fleet-wide and config is per node: on a shared database a rule is removed only once
  every running node's `[learning]` settings agree it sits at zero (a longer-policy node clears the
  stamp a shorter one wrote).
- A rule's `0.00` (aged out) against `-` (never scored) is `SignatureRow.ConfidenceLabel`.
  `confidenceDecay(cfg)` is duplicated in daemon and frontend, like `confidenceThresholds`. The three
  `[learning]` aging keys are pointers (0 = off, absent = default), clamped to `config.MaxAgingDays`
  where the duration is computed — a config.toml edit bypasses `hap config set`.
- **Test trap:** `seedAutonomous` and most fixtures leave `DecayAnchor` zero, so they never age — set it
  to test aging.

## Testing practices
- Unit tests mandatory for behavior changes; fakes over mocks (`internal/fakeherdr`, `newHarness`).
- Socket paths: `testutil.SocketDir(t)`, never `t.TempDir()`. macOS temp paths: `filepath.EvalSymlinks`.
- Real-subprocess code must tolerate a deleted cwd (`llm.Adapter.WorkDir`, `chdirStable`).
- Keep both halves of control-test pairs.
- `newHarness` returns once the daemon's startup passes are over (`Daemon.started`) and their roster is published, so a pane or agent added
  after it is seen once. The control socket is up earlier and does NOT mean ready. A reload ends with a reconcile
  too: wait it out before pushing an agent. Before a second sweep, wait for what the first releases last
  (`autoTaskClaimFor`), not for its audit row.
- **fakeherdr traps:** `AddPane` is a plain shell — use `AddAgentPane` to push status; `events_lost` cases
  need `SetSubscribeReplay(false)`; adding a pane triggers a ~1s resubscribe. The fake implements no
  claude-typed-input setter (`TestReloadPushesClaudeTypedInputToTheHerdrAdapter` is the only proof).

## External facts (verified live; the code cannot prove these)
- `pane read --source recent` is a consuming delta; use `--source visible` to re-read a screen.
- herdr ≥0.7.5 has no `agent send`. `CLI.submitText` routes single-line → `pane send-text` + Enter,
  multi-line → `agent prompt`; legacy `agent send` is a fallback ONLY on exit 2 (exit 1 is returned, never
  retried — a retry is a double send). **Never route a menu digit through paste** — it commits the caret's option.
- A paste into claude reaches its model as untrusted `<pasted_content>`; `[agents] claude_typed_input`
  types instead (`internal/herdr/typed.go`). Pacing, not burst size, is what avoids the paste heuristic.
- A label matching no option commits option 1 — `domain.UnmatchedMenuReply` gates all four send paths
  (`daemon.act`, `handleLLMOutcome`, `handleActionReviewOutcome`, `deliver.Deliver`).
  Send digits (`domain.MenuKeystroke`), not labels.
- AskUserQuestion: preview tabs need digit + Enter, plain tabs commit on the digit — `internal/mcqdeliver`
  presses and re-reads, never plans a series.
  A SINGLE-question form (no ← → tab header, verified 2.1.294): plain commits on the digit and draws a
  numbered "N. Chat about this" below an inner rule — `domain.ParseClaudeMenu` widens to the outer rule
  (`claudeSingleQuestionFrom`) so it is answered by key; parallel AskUserQuestion calls QUEUE and the next
  form is drawn within ~100ms (herdr may still report `working` there). Preview has an unnumbered Chat row
  and needs Enter — it stays on the text route.
  v2.1.339 redrew the tab header as `Ask  Color ✔   Shape   Submit` (no arrows or boxes; focus is reverse
  video only) with a `←/→ to switch` footer on EVERY tab; a one-question form has no tab row (`Ask · Color`,
  no Chat row). Both layouts go through `parseMCQTabHeader` — never test a header glyph directly (a `☐`
  check made every real-Claude MCQ case SKIP). The one-question MULTI-select form (unnumbered `Submit`
  row) has no deliverer and stays unclassifiable (`domain.ClaudeQuestionUnanswerable`).
  herdr (0.9.5) reports a question with a CHECKBOX row focused `done`, its Submit row and plain tabs `blocked`. So the
  classifier takes a multi-tab form at idle/done while a checkbox has focus (`domain.ClaudeCheckboxFocused`), every path
  that types asks `domain.ClaudeQuestionStanding` (`composerRefusal`; `replyRefusal` for a send that may be the
  answer), and a sweep's own tab moves raise status events: `sweepEcho` drops them (and the idle poll's, which takes such a form for a parked agent), or the form is swept forever.
  **Test trap:** `harness.push` sends no `At`, and an event without a time is never an echo.
- Before herdr 0.8.2 `send-keys shift+tab` sends TAB; hap sends CSI Z (`domain.ShiftTab`) until
  `min_herdr_version` ≥ 0.8.2. Shift+Tab inside a claude modal approves the plan — require
  `domain.ClaudeComposerReady`.
- Permission mode is readable only from the pane, only positively (`domain.AgentModeFromPane`); the mode
  cycle is per SESSION, so `SetAgentMode` detects a closed rotation.
- Claude's remote-environment picker reports idle (`domain.ClaudeRemoteEnvForm`).
- Claude 2.1.358 redrew the folder-trust dialog: path BELOW the heading, lowercase key hints, and NOTHING about what the
  folder's settings pre-approve, even when it has some (`ClaudeFolderTrustForm.Unlisted`: the summary must not say
  "nothing"). Under a trusted ancestor it still appears for a folder with settings, and its "No" row is then "No,
  continue without its permissions", which keeps the session. A clean `CLAUDE_CONFIG_DIR` draws the first-launch
  dialog on any machine, without a login (`freshClaudeConfig`).
- Claude's folder-trust dialog (2.1.301, herdr 0.9.1): herdr reports it `blocked` and `agent start`
  refuses with `agent_not_ready`. Unnumbered rows; the caret starts on "No, exit" (it started on the
  trust row in 2.1.206) and Enter commits the caret's row. Claude lists settings.json permissions and
  directories (truncated "…, and N more") but not hooks, env or `.mcp.json` servers. No dialog appears
  under a trusted ancestor folder (`/tmp` and `/workspaces` here — use `/var/tmp` to reproduce).
- agy's trust prompt (agy 1.4.0, herdr 0.9.1) is reported `blocked`, so `agent start --kind agy`
  refuses with `agent_not_ready` in an untrusted folder; `startAgentInPane` tolerates that for agy and
  `startAgyAgent` clears the prompt (before agy 1.5 support every real-agy case silently skipped there).
- Concurrent tool approvals (parallel subagents) are PAGED in one dialog ("1 of 3"); answering a page draws
  the next in place with herdr still `blocked` — no event. Only the post-action self-check sees it
  (`followUpPromptStanding`, gated on `domain.ClaudeModalAdvanced`); every unattended send must arm it.
- Claude commits a permission dialog on the DIGIT alone, so an Enter after it approves the next queued page
  unseen (#564). A mapped Claude menu digit is a KEY (`mcqdeliver.ClaudeMenu`): Enter only when every re-read
  shows `domain.ClaudeMenu.SameStanding` (counter KEPT — never `ClaudeModalAdvanced`) AND the digit MOVED the
  caret onto itself (a digit already under the caret gets no Enter: a late redraw looks identical).
  Every send path asks `domain.ClaudeMenuDigit` — `deliver.Deliver`, `deliverAutonomousClaimed`
  (`delivery.menuDigit`), the LLM promotion. The digit is pressed inline; the settle runs OFF the loop
  (`runClaudeSettle`, via `deliver.Config.SettleAsync` for auto-accept and operator replies), and a settling
  pane is busy to `acquirePane`/`paneBusy` and to the self-check (`armUnblockCheck` defers). Past the
  digit nothing is a delivery failure (auto-accept would retry). The press refuses a dialog other than the
  one DECIDED on (`mcqdeliver.ErrClaudeMenuMoved`: masked `Region` differs; an unparseable decided screen
  still presses) — every page offers the same options. Refused = ignored row + `recaptureRedrawn` (no
  herdr event for an in-place redraw); auto-accept returns the claim without spending an attempt (#571).
  **Test trap:** the daemon fake answers digits through `onKey`; `menuDigits` fails on a text send. Live
  proof: `TestRealClaudePagedApprovalQueueIsFollowed` (operator) and `…LLMPromotedPagedApproval…` (LLM);
  their fake MCP server must log each call on RECEIPT and answer it on a thread, or a stray approval hides.
- One request per herdr socket connection. herdr ≥0.9.0 replays no existing panes on subscribe; `events_lost`
  means resubscribe + resync. Only agent panes get status subscriptions.
- Agent names: `[a-z][a-z0-9_-]{0,31}`, unique. `agent prompt` right after `agent start` may land without
  submitting — don't remove the status-gated retry-Enter loop in `CLI.send`.
- `workspace create` / `tab create` take `--env K=V` (herdr 0.9.5); an unknown option exits 2 before anything is opened.
- `HERDR_BIN_PATH` / `HERDR_SOCKET_PATH` override the binary and events socket.
- Plugin installs (herdr 0.9.5): `<config>/herdr/plugins/github-installations/<id>-<hash>/<generation>/checkout`
  (before: `plugins/github/<id>-<hash>`, reinstalled in place — and that legacy dir is never cleaned up, so a
  PATH link left on it runs the pre-upgrade release forever); every install/update is a FRESH clone in a new `<generation>`.
  The previous one is RETAINED until the herdr servers using it exit, then removed by a later install or
  server startup (herdr docs, `plugins.mdx` "Install and link"; before 0.9.5 it was unlinked at once). So:
  - "My binary exists" does not mean "I am the installed build": only the registry says
    (`selfpath.SupersededBy`, never the install-tree scan — a sibling may be an aborted build). `daemon
    --ensure`/`--restart` from a superseded managed install defer to the registered one
    (`deferToRegisteredInstall`); never under `--replace-only`, which runs inside `[[build]]` while the
    registry still names the install being replaced. `checkOwnBinary` only fires once the files are gone.
  - Anything holding an install path goes stale, then dangles — the operator's `hap` PATH symlink included
    (`internal/shortcut`: finds a link before proposing a location; `Heal` never creates). A stale link in
    an UNWRITABLE directory is never "the link" (`find` reports it as `Link.Blocked` and moves on) — offering
    it is how the TUI row failed forever with EACCES on macOS. Link errors lead with the reason (`cause`):
    the TUI status line is one truncated row.
  - Nothing durable survives in the plugin root: `install.sh` `seed_model` carries the optional model over
    (on the release's checksum), and path-keyed caches must prune (`persistModelID`).
  - A new layout is added to `selfpath.installGlobs`. herdr's per-user install is `~/.local/bin`, where
    `/usr/local/bin` is root's. **Test trap:** the shortcut's mutating entry points refuse inside a test
    binary (`refuseUnderTest`) — that, not the sweep's exclusion list, keeps tests off the real PATH.

Full architecture: `docs/architect/herd-auto-prompter-architecture.md` (FR-/NFR- ids used in comments).
