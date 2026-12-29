# Architecture — Herd Auto Prompter (hap)

> **Single source of truth** for the Herd Auto Prompter Herdr plugin's design.
> Consolidated from the original constitution, requirements, and solution specs
> (now removed) and **reconciled against the shipped code** (module
> `github.com/0xGosu/herdr-auto-pilot`, manifest `herd-auto-prompter` v0.5.3,
> `min_herdr_version` 0.7.0). This document is the authoritative single-page view
> of *what the system is and why it is built this way*, current to the code, and
> still carries the requirement ids (FR/NFR/DR/IR) that code comments reference.
>
> Where the implementation evolved past the original specs, this doc follows the
> code and flags the addition inline (chiefly: the semantic-matching stack, the
> out-of-process embed worker, the daemon-resilience packages, delay-captured
> events, escalation dedup, post-action verify-unblock, and the expanded MCP
> review surface).

## 1. Purpose & Vision

Operators who run many coding agents inside [Herdr](https://herdr.dev) must
babysit every pane: an agent finishes a step and idles, blocks on an approval,
asks a multiple-choice question, or stalls on an error — and nothing progresses
until a human responds. Across a herd of parallel agents this manual attention
is the bottleneck.

**Herd Auto Prompter (hap)** is a Herdr plugin that monitors every agent
session, detects when an agent needs input, and supplies the next prompt or the
correct response — choosing actions *the way this operator would*, learned from
their own past decisions. It advances agents unattended when confident and
escalates to the human when not, so the operator's judgment scales across the
fleet without being replaced by it.

**Target user:** a single operator (engineer / solution architect) driving
multiple agents concurrently, who wants hands-free progress while retaining full
control and auditability.

## 2. Guiding Principles

These principles are load-bearing — every design decision below traces to one.

1. **Learned, not guessed.** Every automated choice is traceable to the
   operator's own observed decisions or explicitly declared preferences.
2. **Confidence-gated autonomy.** The plugin acts automatically only when
   learned confidence exceeds a configured threshold; below it, it escalates.
3. **Safety over throughput.** When a safety rule and an automation opportunity
   conflict, safety wins — always.
4. **Total auditability.** Every automatic decision is recorded with its
   trigger, action, confidence, match method, and rationale.
5. **Fail-safe by construction.** On any uncertainty or error the daemon
   degrades to "do nothing and escalate" — never crash a pane, never take an
   action it cannot explain. *Every optional subsystem (semantic matching, LLM
   fallback, task generation) degrades rather than blocks.*
6. **Local and private by default.** Learning data, history, and audit logs stay
   on the operator's machine. No telemetry. Operator data leaves only through
   two surfaces the operator explicitly configures: the local LLM CLI, and a
   remote task-list storage provider, which carries the task text of the sources
   using it and nothing else (the default provider keeps every checklist local).
   The one other outbound call is the opt-out GitHub release check (NFR-007,
   §13), which sends no data and only reads the latest release tag.
7. **Reversible and interruptible.** A global pause/kill switch halts all
   automation instantly; irreversible operations are never automated.
8. **Host-respecting integration.** Herdr owns the host surface; the plugin uses
   the documented plugin/CLI/socket API and pins `min_herdr_version`.

## 3. Scope — the Four Situations

hap classifies each attention-requiring transition into exactly one of four
in-scope situations, or `unclassifiable` (which escalates):

| Situation | Trigger | Automated behavior |
|---|---|---|
| **Idle / finished** | Agent completed a step and is idle | Prompt toward the next task (declared task source → explicit structured todo in pane history → optional LLM/generator → escalate) |
| **Approval / permission** | Agent awaits a yes/no or permission confirm | Send learned yes/no when confident and not never-auto |
| **Multiple-choice** | Agent asks the operator to pick an option | Select the learned option; unfamiliar option set → escalate |
| **Error / retry** | Agent stalled on an error | Learned retry / skip / escalate, capped at 2 automated retries per error signature |

Single **Operator** role; multi-user access is explicitly out of scope.

## 4. Technology Constraints

| Concern | Choice | Rationale |
|---|---|---|
| Language / distribution | **Go**, single static binary; subcommands `daemon` / `tui` / `mcp` / `embed-worker` / CLI verbs | No runtime dependency; strong concurrency for the monitor loop |
| Herdr events | **Raw socket** `events.subscribe` (JSON) | Long-lived agent-status subscription |
| Herdr notifications (TUI + daemon) | **Raw socket** `notification.show` (JSON), CLI as transport fallback | Reports whether the toast was displayed, so the TUI can fall back to the terminal bell and the daemon can record that an escalation reached nobody |
| Herdr actions | **CLI via `HERDR_BIN_PATH`** (`pane send-text`, `agent prompt`, `pane read`, `pane send-keys`, `pane get`, `pane zoom`, `agent list`, plus `tab focus`, `workspace list`, `tab list` behind the optional `FocusPort`/`LocatorPort`) | Portable across Unix socket / Windows named pipe |
| History / audit | **Embedded SQLite (WAL)** | Transactional, corruption-safe concurrent access, queryable |
| Operator config / rules | **TOML** in the plugin config dir | Hand-editable thresholds, never-auto patterns, classifier manifests, task sources, embedding tuning |
| Daemon coordination | **Unix-domain control socket** (named pipe on Windows) | Sub-second reload propagation, no idle polling |
| Semantic matching | **llama.cpp embedder** (`all-minilm-l6-v2-q8_0.gguf`) + **bleve/FAISS** vector index | Paraphrases of a learned situation match the same rule; degrades to BM25 then exact-hash |
| LLM fallback | **Local LLM/agent CLI** launched with an attached **stdio MCP server** | Agent-native; the model submits its decision via MCP tools, not parsed stdout |
| Classification | **TOML regex/keyword manifests per agent type** | Deterministic, golden-testable |
| TUI | Go TUI framework (Bubble Tea) run as a Herdr pane | Primary control surface; CLI mirrors every capability |

**Build tags.** The native semantic stack is gated so a tag-free build still
works (BM25/exact-hash only): **`cpu`** selects the CGO llama.cpp embedder
engine (`engine_cpu.go`; `engine_stub.go` is the no-CGO fallback), and
**`vectors`** enables bleve's FAISS-backed KNN (`knn_vectors.go`;
`knn_novectors.go` degrades to BM25). Production/CI builds and test with
`-tags "vectors cpu"`.

**Platform.** Linux + macOS first; Windows is a follow-up. The control channel
abstracts Unix socket vs. named pipe so no platform-locked API sits on the
daemon/action path.

## 5. High-Level Architecture

The daemon runs an event pipeline:
**subscribe → (delay-capture) → classify → signature → resolve (semantic) →
decide (gate + safety) → (act | escalate) → log → verify-unblock.**

The decision/learning **domain is pure and Herdr-agnostic** (`internal/domain`)
— it imports nothing from Herdr, SQLite, or the LLM; `TestDomainPurity` enforces
this. All side effects live behind ports, with adapters at the edges. Optional
host capabilities are **optional interfaces** type-asserted at the call site, so
a missing capability degrades gracefully rather than breaking every fake.

```mermaid
flowchart TD
    subgraph Herdr
        HS[Herdr socket: events.subscribe]
        HC[Herdr CLI via HERDR_BIN_PATH]
    end

    subgraph Binary[hap single Go binary]
        subgraph Daemon[daemon subcommand]
            CTL[Control socket listener] --> RLD[Reload / wake handler]
            EV[Event Subscriber] --> DLY[Delay-capture buffer - AfterFunc, burst-coalesced]
            DLY --> CL[Classifier - TOML manifests]
            CL --> SG[Signature Normalizer + Guards]
            SG --> RS[Semantic Resolver: exact-hash / cosine KNN / BM25]
            RS --> DC[Pure Decision Core: confidence gate + graduation]
            DC --> SF[Safety Controls: never-auto, kill switch, rate + retry guard]
            SF -->|act| AX[Action Executor + MCQ sweep/deliver]
            AX --> VU[Verify-unblock self-check]
            SF -->|escalate| ESC[Escalation + Notify + dedup]
            LRN[Learning subsystem] --- DC
        end
        TUI[tui subcommand - Herdr pane]
        CLI[CLI verbs]
        MCP[mcp subcommand - stdio MCP server]
        EW[embed-worker child process - llama.cpp]
    end

    subgraph Store[Local state]
        DB[(SQLite WAL: signatures, decisions, audit_log, agent_rate, error_retries, corrections, kill_events, llm_requests, llm_decisions, signature_embeddings, ...)]
        IDX[(bleve/FAISS index - disposable disk cache)]
        CFG[[TOML: thresholds, never-auto patterns, classifier manifests, task sources, embedding, llm]]
    end

    HS --> EV
    AX --> HC
    ESC --> HC
    VU --> HC

    DC -->|write| DB
    LRN -->|write signatures/decisions| DB
    SF -->|write agent_rate/error_retries| DB
    AX -->|write audit_log| DB
    ESC -->|write audit_log| DB
    SF -.reads latest kill_events every tick.-> DB
    RS <-->|signature_embeddings = source of truth| DB
    RS <-->|KNN / BM25| IDX
    RS -->|EmbedText| EW

    TUI -->|write config/corrections/kill_event| DB
    CLI -->|write config/corrections/kill_event| DB
    MCP -->|write staged llm_decision| DB
    TUI -->|nudge| CTL
    CLI -->|nudge| CTL
    MCP -->|nudge| CTL
    RLD -.re-read.-> DB
    RLD -.reload.-> CFG

    DC -.reads.-> CFG
    CL -.reads.-> CFG
    SF -.reads.-> CFG
    RS -.reads.-> CFG
    DC -->|low-confidence fallback: stage llm_request| MCP
    MCP -->|launch| LLMCLI[Local LLM / agent CLI]
```

### Decision sequence (idle agent, with LLM fallback)

```mermaid
sequenceDiagram
    participant H as Herdr
    participant D as Daemon (pipeline)
    participant S as Store (SQLite/TOML + index)
    participant M as MCP server + LLM CLI
    participant O as Operator (TUI/CLI)

    H-->>D: agent-status transition (idle)
    D->>D: delay-capture via AfterFunc, coalesce burst (latest wins)
    D->>H: pane read (visible/recent buffer)
    D->>D: classify then signature then guards
    D->>S: resolve signature (exact hash then cosine KNN then BM25) + read mode/confidence + latest kill_event
    alt confident rule + passes safety
        D->>S: write audit_log + update signature counter (daemon-owned)
        D->>H: send-text / agent prompt (next task / response)
        D->>H: verify-unblock re-read status, audit delivery_failed if still blocked
    else no confident rule, LLM configured
        D->>S: stage llm_request (context)
        D->>M: launch LLM CLI with MCP (get_context available)
        M->>S: write staged llm_decision (direct)
        M->>D: nudge (control socket)
        D->>D: consume llm_decision, re-gate confidence + never-auto patterns
        alt passes gate & safety
            D->>S: promote to decisions (source=LLM) + audit (stdout captured)
            D->>H: send-text / agent prompt
        else fails / timeout / no submit / @noop
            D->>S: audit (escalated or noop)
            D->>H: notification show (escalation)
            D->>O: surface in TUI
        end
    else low confidence / unclassifiable / never-auto / rate / retry-exhausted / paused
        D->>S: audit (escalated, deduped)
        D->>H: notification show (escalation)
        D->>O: surface in TUI
    end
```

## 6. System Modules

Layered as `cmd → domain (pure) → adapters`, with `internal/daemon` the pipeline
spine (`daemon.go`, `semantic.go`, `sweep.go`, `autosendidle.go` — the idle poll,
hand-out ledger and reclaim — and `tasklistreview.go` — the FR-011 pre-delivery
review).

Supporting packages not otherwise called out below: `internal/config` (TOML load
/ save, defaults, clamps, and the deprecated-key migrations); `internal/logging`
(`logging.Guard`, the panic fence NFR-004 depends on); `internal/taskfile` (the
cross-platform advisory file lock behind the *locked read-modify-write* FR-011
promises for checklist edits + `[-]` reservation); `internal/selfpath` (resolves a
live `hap` binary for `{self}`, the embed worker, and daemon re-exec across plugin
upgrades — an upgrade eventually removes the running binary, so `os.Executable()`
alone names a dead path; herdr ≥0.9.5 first keeps it until the herdr server exits,
so `SupersededBy` asks herdr's registry whether a still-runnable binary is the
installed one, and `daemon --ensure`/`--restart` defer to that install); `internal/buildinfo` (ldflags-stamped version); `internal/updatecheck`
(§13); and `internal/testutil`.

### Ports (adapter boundary — `internal/ports`)

The domain depends only on interfaces. **Core ports:** `HerdrPort` (send/read),
`EventPort` (event subscription), `StorePort` (persistence), `LLMPort`,
`NotifyPort`. **Optional capabilities** (type-asserted, degrade if absent):
`LocatorPort` (workspaces/tabs), `InspectorPort` (pane info/cwd), `FocusPort`
(focus a pane), `EmbedderPort` (semantic embeddings), `TaskGeneratorPort`
(generate a next task via CLI). Each has fakes for unit tests
(`internal/fakeherdr`).

### Pipeline (daemon)

- **Event Subscriber** *(`EventPort`, inbound — `internal/herdr`)* — maintains the
  raw-socket `events.subscribe` connection, delivers `AgentTransition` into the
  pipeline, tracks the monitored-agent set, reconnects with exponential backoff.
  Never sends input while disconnected.
- **Delay-capture** *(daemon)* — an attention transition is **not** classified
  immediately: a per-pane `time.AfterFunc` waits `capture_delay` (default ~10 s
  on an agent's first event, ~2 s after) then re-enters the main loop via
  `delayedTr`, so the agent TUI has painted and event bursts coalesce (latest
  wins, one capture per burst).
- **Classifier** *(`internal/classify`, config-driven)* — classifies pane content
  into `idle | approval | choice | error | unclassifiable` using per-agent-type
  TOML regex/keyword manifests. No match or parse error → `unclassifiable`.
- **Signature Normalizer** *(pure — `internal/domain`)* — produces a stable
  *situation signature* and applies guards (§7).
- **Semantic Resolver** *(`daemon.resolveSignature` + `internal/match`,
  `internal/embedder`, `internal/reembed`)* — maps the freshly computed signature
  onto a learned key via embedding + vector search, falling back to BM25 then
  exact hash (§7). Degrades, never blocks.
- **Decision Core** *(pure — `internal/domain`)* — computes confidence, enforces
  thresholds and graduation, applies per-situation resolvers, decides
  `act | escalate | consult-LLM` (§8).
- **Safety Controls** *(pure + config — `internal/domain`)* — never-auto matcher,
  suspected-irreversible heuristic, kill switch, runaway guard, per-error retry
  ceiling. Any control can veto any action (§9).
- **Action Executor** *(`HerdrPort`, outbound — `internal/herdr`)* — delivers
  decided input — typed as keys when single-line, pasted via `agent prompt` when
  multi-line — reads panes, emits
  notifications. For multi-tab MCQ forms it uses the **sweep** (`sweep.go`,
  Right-arrow protocol) to capture every tab and `internal/mcqdeliver` to press
  the answer series **adaptively** (digit → re-read → Enter only if the answer
  didn't commit), because a digit commits on plain option lists but only moves
  the caret on preview forms. Never acts without a durably-committed audit record.
- **Verify-unblock** *(`internal/verifyunblock`)* — after delivering a reply to a
  blocked agent, re-queries status after a fixed 1s (`unblockCheckDelay`; the old
  `limits.verify_unblock_ms` key is warned-and-ignored); if still blocked, appends
  a `delivery_failed` diagnostic audit row.
- **Escalation** *(daemon)* — routes uncertain paths to escalate + audit + notify,
  with a **dedup window** (fixed internal constants `escalationDedupWindow` +
  `escalationDedupJitterPercent` = 5% in the daemon package — not
  operator-configurable, `domain.NormalizeForDedup`) so a re-fired identical
  situation doesn't spam the operator; a resolved-window dedup gates on a
  *delivered* answer.
- **Deferred-send staleness** *(daemon)* — before injecting an answer that waited
  on an LLM consult or action review, the pane is re-read and the situation must
  still be the one that was decided (`domain.SignatureHeldStill`). Exact content
  hash is the primary test; when it fails, the salients may still differ by up to
  `staleDeferredSendJitterPercent` (15%, a separate daemon constant) by trigram
  Jaccard, so an agent CLI's dynamic status line repainting during a minutes-long
  consult does not read as "the pane moved on" and escalate a confident answer.
  The fuzzy path is confined to **unstructured pane-tail salients**: a structured
  salient (approval verb + options, choice options, error summary) is short and
  identity-bearing, so a one-word target swap ("apply … to the *test* service" →
  "*live* service") stays ~86% similar and would fuse two different approvals —
  those require an exact match (`domain.StructuredSalient`). Situation type is
  asserted separately (the fuzzy compare sees salients only), an over-masked
  signature never matches at all (its hash is empty), and a tolerated drift
  re-screens the fresh pane through never-auto + suspected-irreversible — the
  pre-consult screen no longer covers text that changed since. Measured at the
  default salient window: a status-line repaint is 9-13% away, the nearest
  pane-tail false accept (same scrollback, question line swapped) 21%.

### Learning Subsystem *(domain, daemon-owned writer)*

Records confirmations/corrections, updates graduation counters, keeps graduation
permanent (a correction records a decision but never auto-demotes a graduated
signature), maintains correction lineage. Operator *correction records* are
written directly by front-ends; the daemon **re-derives** the affected
signature's counters from those records on reload. The sole exception is an
explicit operator **reset**, which writes a graduated signature back to shadow
directly (and stamps a `decision_floor_id`).

### Semantic stack *(`internal/embedder`, `internal/match`, `internal/reembed`)*

- **Embedder** — adapts llama.cpp bindings to `EmbedderPort`, loading the bundled
  MiniLM GGUF **CPU-only**. The production embedder runs the CGO engine in an
  **out-of-process `hap embed-worker` child** over a framed pipe: a native
  `GGML_ASSERT → SIGABRT` is uncatchable in Go, so isolating it in a child turns
  a crash into a transport error instead of killing the daemon (fix for #60). It
  **latches a degraded mode after N consecutive failures** (a fixed 5; fast-fails
  `ErrDegraded` thereafter), is **stall-guarded** (defaults 2 s warm / 30 s
  cold-load, raced via `select`), truncates input to the model context window to
  avoid a position-embedding SIGABRT, and L2-normalizes vectors. `Dims()` stays 0
  until the first successful embed, keeping the daemon select loop off the cold
  model load. The two stall-guard budgets are configurable
  (`embedding.{embed_timeout_ms,warm_timeout_ms}`) and are forwarded to the
  worker child in its environment so parent and child hold the same budgets; a
  model larger than the bundled MiniLM otherwise exceeds the defaults on every
  call and latches semantic matching off for good. The number of back-to-back
  failures that trips that latch is a fixed constant
  (`embedder.DefaultMaxConsecutiveFailures`), not operator-configurable. The
  embedder exposes an optional `Diagnostics()` (timeout/failure counts, the
  budgets in force, the last error) which the daemon publishes in the heartbeat,
  so `hap status` can tell a merely-slow model from a broken one and name the
  key to raise. Any `[embedding]` change rebuilds the embedder, clearing the latch.
- **Matcher** — a **bleve v2** index (disk-backed under the state dir) providing
  scoped KNN (FAISS via the `vectors` tag) and BM25 text search. **SQLite
  `signature_embeddings` is the source of truth; the index is a disposable cache**
  rebuilt from SQLite at daemon start and on model change (mem-only scorch does
  not serve KNN, so it must stay disk-backed). Rebuild happens off-lock into a
  generation dir, then swaps.
- **Reembed** — reconciles persisted `signature_embeddings` with the currently
  configured model (re-embeds rows whose model/dims drift), shared by
  `initSemantic` and the `hap signatures reembed` maintenance path; a newer
  generation can abort a stale pass.
- **Signature search** *(`App.SearchSignatures`, front-end read)* — operator-facing
  search over learned rules, exposed as `hap signatures search` and the TUI Rules-tab
  `/`. Keyword mode is a case-insensitive substring over each rule's fields + salient
  text. Semantic mode embeds the whole query with a **standalone** embedder (like
  Reembed — the control socket carries no reply channel, so front-ends embed directly)
  and ranks rules by cosine over the stored vectors — a linear scan (vectors are
  L2-normalized, so cosine is a dot product), so it needs neither the daemon nor the
  `vectors` tag, only the embedding model. Recall-oriented: top-N above a lenient floor,
  scores shown; drifted/dimension-mismatched vectors are skipped, and it degrades to a
  clear error (never a partial ranking) when embedding is disabled or the model is absent.

### MCP LLM Adapter *(`LLMPort` — `internal/llm`, `internal/mcpserver`)*

For low-confidence situations with an LLM configured, the daemon stages an
`llm_request` (context) and launches the operator's LLM/agent CLI with an
attached stdio MCP server (the `mcp` subcommand) exposing `get_context` and
`submit_decision`. The submitted decision is staged as an `llm_decision`, then
**re-gated by the same confidence + never-auto controls** before it can act.
Stdout/stderr are captured for audit only. No submit / timeout → escalate.

The CLI is launched in the monitored **agent's own working directory** (from
`pane get`, preferring `foreground_cwd`) so it reads that project's instructions
and tool config; `llm.run_in_agent_cwd = false` keeps hap's directory instead, and
an unknown or deleted directory falls back to it rather than failing the run.
`learn_from_user_command` is exempt — it edits a project's memory file, so it
requires the agent's directory and refuses without one.

### Resilience *(`internal/daemonlock`, `internal/daemonhealth`, `internal/crashguard`)*

- **daemonlock** — a file lock guaranteeing a single monitoring daemon per state
  directory, recording holder pid + version so `hap daemon --ensure` can replace
  a daemon spawned by an older binary.
- **daemonhealth** — a persisted heartbeat the live daemon refreshes, so
  out-of-process commands (`hap status`, TUI) can tell a healthy daemon from a
  hung/degraded one (a flock alone can't reveal a wedged process).
- **crashguard** — turns a crash-loop into a graceful self-limiting degrade:
  records each boot, and when boots cluster too tightly it auto-disables the
  embedder (latching) or stops respawning.

### TUI / CLI / shared frontend *(`internal/tui`, `internal/cli`, `internal/frontend`)*

`internal/frontend` is the **shared view/command layer** both front-ends use, so
TUI and CLI have identical functionality (FR-022): monitored agents, pending
escalations, audit log + corrections, tasks, threshold/rule editing, pause/kill
and its history. Operator-owned mutations are written directly to the DB/TOML in
a transaction, then the daemon is nudged to reload. Front-ends never write
daemon-owned hot-path rows (with the two narrow exceptions listed in §11).

The Config tab's two conveniences have CLI twins as well: the `hap` symlink
shortcut is `hap link` (both go through `internal/shortcut`, which finds an
existing link anywhere on `PATH` before proposing `/usr/local/bin` or
`~/.local/bin`; `hap update` repoints a link the install left dangling), and
the daemon-stderr viewer is `hap status --stderr`.

**TUI instance limit** *(`internal/tuisession`)*. Each TUI re-reads the whole
state on a 2s tick and shells out to herdr per agent, so instances left open in
other tabs cost real CPU for a view nobody reads. Every `hap tui` registers in
`<state>/tui-sessions/`, holding an advisory lock on its record for its whole
run — liveness is therefore proved by the lock, never by probing a pid, so a
recycled pid can never be mistaken for a TUI (the same guarantee `daemonlock`
gives). The refresh path sweeps (throttled to 10s): the oldest sessions past
`[tui] max_instances` (default 1, `0` = unlimited) get SIGTERM, which is the
ordinary "pane closed" exit, and the sweeping instance reports the pids it
asked to close. Only the NEWEST live session signals, and it only ever signals
peers older than itself: the second half keeps two TUIs starting at the same
moment from closing each other, and the first keeps the grace below meaningful
by making signalling single-writer (with three TUIs, a middle session and the
newest would otherwise each SIGTERM the oldest, neither aware of the other). An
unreadable registry or an unsignallable peer leaves everything running: the
limit is a performance guard and never a reason for a TUI to fail.

Three bounds are load-bearing. **A peer already asked to exit is left alone for
`signalGrace` (60s)**: `cmd/hap` releases its signal handler on the first signal
so a wedged process stays killable, so a second SIGTERM from the next 10s sweep
would kill the TUI where it stands — no terminal restore, no store close. (The
submit-retry drain is not among the stakes; any signalled exit forfeits it, as
`shutdownSignals` documents.) Past the grace it has plainly ignored the request
and signalling again is the right escalation. **`claim` truncates the record the
moment it takes the lock**, so a reused pid can never be read carrying its dead
predecessor's start time (which would make the newest TUI look like the oldest
and close it). **A peer whose recorded process identity differs from ours is
neither counted nor signalled** — a state dir reached from two pid namespaces (a
container and its host sharing a bind-mounted home) is the one case where flock
still says "live" while the pid names someone else entirely; an unknown identity
on either side degrades to trusting the pid.

Closing a plugin pane's process does not restart it: herdr respawns a *shell*
in the pane when a launch command exits, so the limit cannot oscillate between
two TUI panes re-closing each other.

**Self-update surface.** `internal/frontend/updatestatus.go` exposes the cached
release check to both front-ends: the TUI header renders the running version and,
when a newer release exists, `↑ vX.Y.Z available`; `hap update` performs the
upgrade by shelling out to `herdr plugin install <repo> --yes`, then prints the
`daemon --ensure` hand-over step naming the NEWLY installed binary by absolute
path (an install does not repoint `hap` on `PATH`, so a bare `hap daemon --ensure`
could hand the daemon back to the build just replaced). It refuses on a non-release
(`plugin link`) build without `--force`, which would otherwise overwrite the
developer's checkout. See §13 for the privacy carve-out the check needs.

## 7. Situation Signatures, Guards & Semantic Resolution

### Signature construction

A **situation signature** is the normalized fingerprint used to match a live
situation against past decisions (`domain.ComputeSignatureN`). It retains:

- The **situation type** and **agent type** — signatures are scoped per agent
  type, so one agent's habits never leak into another's.
- The **salient decision content** — the normalized option set (multiple-choice),
  or the permission verb/action **plus** the normalized option set (approval).
  Folding options into approvals keeps different screens that share a verb (a
  plan approval and a command approval both phrased "…to proceed?") from
  colliding into one rule. *(Exception: the remote-environment picker is exempt —
  its environment labels are the learned action.)*
- **Masked volatile tokens** — absolute paths, hashes, line numbers, timestamps,
  UUIDs, and similar spans become typed placeholders, so prompts differing only
  in volatile tokens collapse to one signature.
- **Redacted agent-TUI chrome** *(pane-tail salients only, gated on agent type)* —
  for `claude`, `domain.StripClaudeChrome` deletes the startup banner, the
  horizontal rules, the live spinner/token-counter line, the permission-mode
  footer, herdr's status bar, and the trailing composer line; for `codex`,
  `domain.StripCodexComposer` deletes the composer (applied earlier, in
  `Classify`). Chrome is byte-identical across unrelated panes, so leaving it in
  both inflates similarity between different screens and consumes the
  `pane_salient_chars` window that should hold what the agent said. The strip
  runs BEFORE the window is taken, and only ever deletes lines it can positively
  identify — an unrecognized line is kept, so two different screens stay
  different. A pane that is nothing but chrome now trips the over-masking floor
  and escalates, instead of minting a degenerate rule.

`SignatureResult.Raw` is the never-remapped literal content hash; `.Signature`
is the (possibly remapped) learning key; `.Salient` is the masked salient text.

Two guards keep signatures honest:

- **Variance guard.** If decisions under one signature show high disagreement, it
  is treated as low-confidence and escalated until the operator disambiguates.
- **Over-masking floor.** If normalization masks away most salient content, the
  situation is `unclassifiable` and escalated rather than matched on a degenerate
  signature.

### Semantic resolution chain *(`daemon.resolveSignature`)*

Because operators phrase and agents render the "same" situation many ways, the
daemon resolves a fresh signature to a learned key through a **degrade-never-block**
fallback chain (each step stamps a `match_method` recorded in the audit log):

1. **Pass-through** — if the signature is empty, `embedding.disabled`, or the
   index isn't ready yet → keep the hash key (`match_method = exact`).
2. **Exact-hash fast path** — if the raw hash is already a known signature → reuse
   it without ever calling the embedder (`exact`).
3. **Cosine vector search** — embed the salient text, KNN within the
   `(situation_type, agent_type)` scope; a hit at cosine ≥ `similarity_threshold`
   (default **0.90**) remaps onto the learned key (`cosine`). Approvals
   additionally require compatible option sets (`ApprovalRemapCompatible`,
   issue #155) so a shared verb can't merge different screens.
   **Short PANE-TAIL salients never reach this step, on either side.** Below
   `embedding.min_salient_chars` (default **100**, measured on the masked
   salient — `domain.EmbeddableSalient`) an embedding is not discriminative:
   any two near-empty screens land above the threshold, so one almost-empty
   learned rule silently answers every unrelated situation. The floor is
   enforced three times so it cannot be reached from either direction — the
   incoming situation skips the embed call, a newly minted short rule is
   persisted with no vector, and an existing short rule is stripped of its
   vector by `reembed.Reconcile` (at every daemon start and `[embedding]`
   reload, which is what heals an existing database with no migration) and
   vetoed again as a *vector*-search candidate. Such a rule stays reachable by
   BM25 and by exact hash; only cosine is closed to it — the veto in step 3's
   accept filter is not repeated in step 4, so a candidate cosine refused for
   being below the floor can still be chosen by text in the same call. **Structured salients are exempt
   at any length** — they are short by construction
   (`permission:proceed | options:no;yes` is 35 characters), so a length floor
   over them would disable cosine paraphrase matching for approvals, choices and
   errors; they are distilled identities already guarded by
   `ApprovalRemapCompatible` and `StructuredSalient`.
3b. **LLM-as-a-judge re-ranking** *(opt-in, `llm.reranking_command`)* — with a
   judge configured, step 3's threshold is a **filter** rather than the
   decision. Every candidate the accept filter admits at cosine ≥
   `similarity_threshold` (up to `llm.reranking_max_candidates`, which is also
   the vector search's *k* here) is numbered and listed for a one-shot CLI,
   which answers with a JSON array `[{"id": <n>, "score": <0-1>}]` ordered by
   relevance. Entries below `llm.relevance_score_threshold` are dropped and the
   rest truncated to `llm.reranking_top_k` (`match_method = rerank`, score = the
   judge's relevance for whichever entry is used).

   The engine **walks** that list rather than taking its head. The judge ranks by
   relevance and cannot see a rule's learned state, so its best match is often
   one hap may not act on — still in shadow mode, below its confidence
   threshold, naming an option the screen no longer offers. Each affirmed rule
   is put to `domain.Decide` in order and the first that does not escalate is
   acted on; if none can, the HEAD escalates, since that is the rule the
   operator should be asked about. `top_k` is therefore the depth of the walk,
   and must be at least 1.

   Three properties make it safe:

   - **The candidate set is accept-filtered BEFORE the judge sees it.** The
     `min_salient_chars` veto and `ApprovalRemapCompatible` (issue #155) both
     run first, so the judge can never pick a candidate the ordinary pass
     would have refused — those gates are not delegated to a model.
   - **An EMPTY verdict is terminal and skips step 4.** It mints a new key
     (`match_method = rerank_veto`). This is the whole feature: the judge
     exists to override a false positive the embedding produced, and step 4
     runs "equally when the vector search ran cleanly but found nothing above
     `similarity_threshold`" — so a veto that fell through would be re-admitted
     by BM25 and change nothing, while looking like it worked.
   - **A judge FAILURE is not a veto.** Missing binary, timeout, non-zero exit,
     prose with no array, a duplicate or out-of-range id: all degrade to the
     answer step 3 would have given. The veto is an empty array, or equally a
     verdict whose every entry scored below `llm.relevance_score_threshold`.

   The run is a subprocess with a 30-second budget, and `resolveSignature` runs
   on the daemon select loop, so it CANNOT run there. The cosine pass returns a
   plan, `decideAndAct` suspends, and the decision resumes in
   `daemon.handleRerankOutcome` — one flight per agent, keyed on `sig.Raw`
   (there is no learning key yet), cancelled when the agent goes back to work
   or a human interacts. Verdicts are memoized per (raw hash, rendered
   candidate listing) so a parked pane re-capturing every attention event costs
   one run, not one per event; the listing carries each rule's learned action,
   mode and confidence, so a corrected rule is judged again rather than served
   an answer about what it used to do.

4. **BM25 text fallback** — whenever step 3 did not remap: no embedding was
   available (skipped by the floor, embedder degraded, errored, or a `!vectors`
   build), **and equally when the vector search ran cleanly but found nothing
   above `similarity_threshold`**. Normalized-BM25 text match remaps (`bm25`).
   The two matchers miss in different ways — an embedding can land below the
   threshold on a screen that is a near-verbatim render of a learned one — and
   minting a new key there costs a fresh escalation plus a rule that re-graduates
   from scratch.

   **Two bars, selected by whether cosine already had its say.** A situation
   that reached here WITHOUT an embedding verdict — a pane-tail salient below
   `min_salient_chars`, or anything at all when the embedder is unavailable — is
   held to `bm25_min_score` (default **0.35**); for a below-floor rule that is
   its only matcher, so a higher bar would strand it on exact hash, which the
   floor exists to avoid. A situation whose vector search RAN and refused it is
   held to `bm25_highbar_score` (default **0.70**), because admitting it on a
   bag-of-words score means overriding a stronger signal with a weaker one. That
   population is exactly `domain.EmbeddableSalient`: structured salients at any
   length plus pane-tail salients at or above the floor.

   **A structured salient cosine refused is not retried by text at all**
   (`daemon.bm25RetryAllowed`) — a rule, not a threshold, for two independent
   reasons. First, BM25 knows how many terms differ, never WHICH: an approval
   whose TARGET changed (`… to the test service` → `… live service`) and one
   whose verb was harmlessly reworded score within parts per million of each
   other (~0.658 over a 25-rule corpus), so no bar admits one and refuses the
   other. Second, the score is not stable enough to threshold: normalized BM25
   divides by a SECOND search (`textSelfScore`) that is not snapshot-consistent
   with the first, so on an incrementally built index — which is every
   production index, since each minted signature calls `matcher.Add` — a
   background segment merge landing between the two inflates the ratio.
   Measured over 40 identical trials: 0.658 in 80%, and 0.766 / 0.813 / 0.861 /
   0.944 / **1.000** in the rest. This keeps signature resolution consistent
   with `SignatureHeldStill`, which already refuses fuzzy matching for
   structured salients on the deferred-send drift check.

   (That normalization instability is pre-existing and affects `bm25_min_score`
   too; it is tolerable there only because the margins are wide — near
   duplicates score 0.45–0.87 against partial overlap at 0.10–0.15.)
5. **Mint new** — no match keeps the raw hash as a new key and persists its
   semantic identity (`signature_embeddings` row: salient always, vector when
   available) so later paraphrases can match it. Write/index failures only cost
   *future* matching; the decision continues on the hash key.

Any embed/match error is recorded (`embed_error`) so an escalation can explain
why it fell back. The whole chain never panics and never stalls the select loop.

## 8. Learning & Decision Model

**Modes (per signature).** *Shadow* — the plugin suggests, the operator
confirms/corrects, no autonomous action. *Autonomous* — the plugin acts
automatically when confidence clears the threshold.

**Confidence** is a recency-weighted agreement ratio over a signature's decision
history (recent decisions weigh more). An explicit **operator confirmation**
weighs more than a passive auto-send or an aging vote (`learning.confirmation_weight`,
default 2×); corrections are not boosted.

**Graduation (shadow → autonomous)** requires BOTH (a) **N consecutive
consistent confirmations** (`learning.graduation_n`, default 1) AND (b)
confidence above the applicable threshold.

**Graduation is permanent.** Once autonomous, the confirmation count is frozen; a
later correction is still recorded (so confidence and the gate reflect it, and a
run of corrections can drop confidence below threshold and force escalation) but
the mode never auto-reverts. The only path back to shadow is an **explicit
operator reset**, which zeroes the count and stamps a `decision_floor_id`
(pre-reset decisions become history-only, excluded from confidence and
graduation, so the score reads a fresh 1.0) while still surfacing the learned
answer as the suggestion — trust is re-earned by re-confirming.

**Confidence ages.** The agreement ratio is timeless, so on its own a rule
confirmed once a year ago would answer forever and a rule whose screen no longer
occurs would stay in every candidate set. `domain.LiveConfidence` therefore
subtracts a time-based penalty (`domain.ConfidenceDecay`): nothing for
`learning.confidence_decay_grace_days` after the rule's **decay anchor**, then
1/`learning.confidence_decay_days` per day, floored at 0. The anchor
(`signatures.decay_anchor_at`) is the rule's creation or the last explicit
operator act that vouched for it — a processed correction, a raise of the streak,
a reset (`domain.RestartDecay`) — never an LLM answer, an auto-accept or the rule
firing. The newest operator decision in the scored history floors it
(`domain.EffectiveDecayAnchor`), so a confirmation recorded by a node on an
older build still renews. Aging only lowers the score the confidence gate reads:
it never changes a rule's mode and never feeds the variance guard, so an aged
autonomous rule escalates `below_threshold` with its learned answer as the
suggestion and one confirmation restores it. A rule under its threshold only
because it aged goes to the operator even when an LLM is configured — the
consult cannot renew it; a contested rule keeps the LLM fallback.

The daemon's daily retention sweep does the bookkeeping a read cannot
(`daemon.expireStaleRules`): it stamps unanchored rows (databases from before
aging, older nodes) with the time it first sees them, records when it first
**observed** a rule at zero (`signatures.zero_since_at`), and deletes a rule —
with its decisions, embedding and snapshot — once that observation is older than
`learning.stale_rule_removal_days`. The window is measured from the observation
rather than computed from the anchor so that enabling aging, or shortening it,
can never delete a rule that was not first shown at zero for the whole window;
for the same reason the stamps are cleared whenever aging or removal is off.
On a shared database a rule is removed only once every running node's settings
agree it sits at zero.

**Per-situation thresholds.** Each situation type (idle, approval, choice, error)
has its own operator-configurable confidence threshold.

**Per-situation resolvers:**

- **Idle** — next-task resolution in priority order: (1) operator-declared task
  source (next unchecked item); (2) fallback inference from an agent-emitted
  explicit structured signal (todo/checklist/numbered plan) — gated only by the
  variance-guard **minimum-agreement floor** (`confidence_thresholds.minimum`),
  not the
  higher idle threshold; (3) optionally a configured **task generator**
  (`TaskGeneratorPort`, `task_generate_command`) or the LLM. Free-form prose is
  *not* inferable. If nothing confident is available → escalate; never synthesize
  an arbitrary "continue".
- **Approval / choice** — learned yes/no or learned option match; unfamiliar
  option set → escalate.
- **Error** — learned retry/skip/escalate, bounded by the daemon-owned
  per-error-signature retry ceiling (`limits.max_error_retries`, default 2); on
  exhaustion → force escalate. Exempt while full self-prompting is active with
  `honour_limits = false`, which makes the whole `[limits]` section inert
  (`domain.RateLimits.Inert`): the ceiling then never fires and `retry_exhausted`
  is never raised.

**`@noop` decisions.** An explicit "no reply needed" answer (from the LLM or a
learned rule) is audited and learned like any decision — the runaway counter
advances — but nothing is sent to the pane, breaking the LLM↔agent nudge loop on
idle/done status reports. A `@noop` still keys the resume-dedup so a self-flapping
agent can't silently re-fire it forever.

**Hybrid LLM fallback.** When no confident learned rule applies and an LLM is
configured, the plugin may consult it — but any LLM-derived action re-enters the
same confidence gate and safety controls. On LLM unavailability, timeout, or
unparseable output → escalate.

## 9. Safety Controls

Safety controls are first-class components on the action path; each can veto any
automated action.

- **Never-auto allowlist.** Regex/keyword patterns for irreversible operations
  (force-push, destructive filesystem ops, deploy/publish, credential changes).
  Any match is escalated regardless of confidence or mode. A default seed set
  ships; the operator extends it via TOML (`safety.never_auto_rules`).
- **Corpus regression gate.** Seed patterns are validated against a maintained
  corpus of known irreversible-op prompts
  (`internal/domain/testdata/irreversible_corpus.txt`); CI fails if any entry
  goes unmatched.
- **Suspected-irreversible heuristic.** A prompt showing destructive indicators
  but matching no explicit never-auto pattern biases toward escalation. The
  heuristic set is seed-only (`domain.SeedHeuristicNeverAutoRules`, kind
  `NeverAutoHeuristic`) and is not operator-extensible: the old
  `[[safety.indicator_rules]]` / `safety.irreversible_indicators` keys are
  deprecated and, on load, merge into `never_auto_rules` / `never_auto_patterns`
  as STRICT rules. Individual seed rules can be silenced by id via
  `safety.disabled_seed_patterns` (`hap config rules disable-seed`).
- **Global pause/kill switch.** Instantly halts all automated prompting across the
  herd, from either the TUI or CLI. Implemented as an **append-only event table**
  — the daemon reads the *latest row every pipeline tick*, so a kill takes effect
  immediately even before the reload nudge arrives, while every toggle is
  preserved for audit.
- **Runaway-loop guard.** Per agent: no more than **50 consecutive** automated
  prompts without intervening human interaction, and no more than **10 per
  minute** (`limits.max_consecutive_auto_prompts` default 50,
  `max_auto_prompts_per_minute` default 10). On either ceiling, automation for
  that agent pauses and escalates. Unattended `enable_auto_send_task_when_idle` task
  hand-outs are exempt from the consecutive counter and never pause on the
  per-minute ceiling (they defer to a later sweep), since the operator opted
  into unattended repeated sending for that source.
- **Stranded-hand-out reclaim, with a ceiling.** A reserved `[-]` item is
  returned to `[ ]` when its hand-out was never confirmed and the agent is
  parked again (`task_reservations`), so the queue self-heals instead of
  draining into permanently reserved items. Two bounds keep that from becoming
  its own runaway: only a `[-]` the daemon reserved is ever released, and after
  **3** unstarted hand-outs of one item it is left `[-]` and escalated.
- **Escalation on uncertainty.** Every uncertain path routes to escalate + audit
  + notify — never a silent drop.

## 10. Data Model

Persistence is **SQLite (WAL)** (`internal/store`, schema is one embedded Go
string plus additive `ALTER TABLE` migrations) for history/audit, **TOML** for
operator-editable config, and a **disposable bleve index** cache on disk.

```mermaid
erDiagram
    OPERATOR ||--o{ CORRECTIONS : authors
    OPERATOR ||--o{ KILL_EVENTS : toggles
    SIGNATURES ||--o{ DECISIONS : accumulates
    SIGNATURES ||--o| ERROR_RETRIES : counts
    SIGNATURES ||--o| SIGNATURE_EMBEDDINGS : identified_by
    DECISIONS ||--o{ AUDIT_LOG : produces
    AUDIT_LOG ||--o| AUDIT_LOG : corrects
    AGENTS ||--o{ AGENT_RATE : tracked_by
    CORRECTIONS }o--|| AUDIT_LOG : amends
    LLM_REQUESTS ||--o| LLM_DECISIONS : answered_by
    LLM_DECISIONS ||--o| DECISIONS : promoted_to

    SIGNATURES {
        text signature PK
        text situation_type
        text agent_type
        text mode
        int consecutive_confirmations
        real cached_confidence
        text guard_state
        int decision_floor_id
        int updated_at
        int decay_anchor_at
        int zero_since_at
    }
    DECISIONS {
        int id PK
        text signature FK
        text situation_type
        text agent_type
        text chosen_action
        text source
        real confidence_at_decision
        int is_correction
        int created_at
    }
    AUDIT_LOG {
        int id PK
        int decision_id FK
        text agent_id
        text agent_type
        text signature
        text situation_type
        text trigger
        text input
        text action_or_escalation
        text status
        text suggestion
        real confidence
        text rationale
        text match_method
        real match_score
        text embed_error
        text llm_output
        int llm_confidence
        text pane_excerpt
        int corrects_audit_id FK
        int created_at
    }
    SIGNATURE_EMBEDDINGS {
        text signature PK
        text situation_type
        text agent_type
        text model
        int dims
        blob vector
        text salient
        int created_at
    }
    LLM_REQUESTS {
        text request_id PK
        text signature
        text situation_type
        text agent_type
        text agent_id
        text context_json
        text status
        int created_at
    }
    LLM_DECISIONS {
        int id PK
        text request_id FK
        text signature
        text situation_type
        text agent_type
        text action
        text option_id
        text task_actions_json
        text send_task
        int confident_score
        text rationale
        text captured_output
        text status
        int created_at
    }
    KILL_EVENTS {
        int id PK
        text state
        text scope
        text author
        int created_at
    }
```

**Tables (`internal/store/store.go`).**

| Table | Role |
|---|---|
| **signatures** | Per-signature learning state: mode, confirmations, cached confidence, guard state, `decision_floor_id` (operator reset), `decay_anchor_at` / `zero_since_at` (confidence aging) |
| **decisions** | Every learned/observed decision (operator/rule/LLM), incl. corrections; feeds confidence and lineage |
| **audit_log** | Append-only trail; records `match_method`/`match_score`/`embed_error` (resolution provenance), `llm_output`, and `corrects_audit_id` lineage |
| **agent_rate** | Per-agent consecutive/windowed counters + pause flag for the runaway guard |
| **error_retries** | Daemon-owned per-error-signature retry counter; reset on resolution/correction |
| **corrections** | Front-end-written correction records amending an audit entry; consumed by the daemon |
| **kill_events** | Append-only pause/kill/resume log; latest row = current effective state |
| **llm_requests** | Daemon-staged LLM context (`get_context` reads these) |
| **llm_decisions** | `mcp`-written LLM submission (`submit_decision`); consumed, re-gated, promoted into `decisions` |
| **llm_retries** | Queue of audit rows to re-ask the LLM about |
| **signature_embeddings** | **Semantic source of truth** — vector + salient per signature, scoped by situation/agent type |
| **signature_snapshots** | Pane-excerpt provenance per signature (inspection/debugging) |
| **task_reservations** | The `[-]` a daemon hand-out wrote, with the `terminal_id` that owns it — only a reservation hap itself holds may be released |
| **task_handouts** | Durable ledger of unattended hand-outs (FR-011): confirms on a `working` transition, drives the ~2-min reclaim, and enforces the 3-hand-out ceiling |
| *(own file)* **`<state>/orchestrator-events.db`** | NOT a store table: the machine-local, append-only event log behind `hap stream orchestrator` (`internal/streamlog`). AUTOINCREMENT seq is the resume cursor; every hap process on the machine appends best-effort after its change commits (the daemon through a queue, off its select loop); 7-day event retention pruned by the daemon. Dedupe keys are a separate `marks` table that outlives the events — an escalation's mark is forgotten only once it is no longer pending. It also holds the reader's side: the seq the orchestrator last acknowledged (`--resume last`) and when its `--once` watches returned (the `watch=` advice), which reset with the log |
| **task_lists** | The `database` task-source provider's checklists: one row per `(node_id, name)` holding the whole markdown list, an `agent_name` label and a `revision` every write compare-and-swaps on (no file lock). Addressed as `db://<node>/<name>`; node-owned like every operational table, but an operator on another node may edit a row through the unified Tasks view — the owning daemon re-reads before each hand-out. Under the turso engine these rows sync with everything else |
| **agent_names** | Friendly short-name mapping + per-agent disabled flag + terminal id |
| **operator** | Single operator identity row anchoring correction/kill authorship |

TOML config (not in SQLite): per-situation `confidence_thresholds` (+ the
minimum-agreement floor is `confidence_thresholds.minimum`), `learning`
(graduation N, confirmation weight), `limits` (error-retry ceiling, rate
ceilings — the escalation-dedup window and jitter are NOT configurable; they are
fixed daemon constants), `safety` (never-auto patterns + rules, the global seed
toggle, and `disabled_seed_patterns` for silencing one seed rule by id),
classifier manifests, `capture_delay`, `task_sources` (+ generate command),
`task_source_provider` (the DEFAULT task-list storage backend — provider enum,
one shared credential `env_file`, per-provider subtables — which each
`[[task_sources]]` entry may override with its own `provider`/`gist_id`),
`embedding` (model_path, similarity/BM25 thresholds, context window, stall
guards, `min_salient_chars`, `pane_salient_chars`, disabled — embedding is CPU-only; `gpu_layers` is
warned-and-ignored), `llm` (argv templates + timeouts, per-command env/env_file,
optional rewrite-action review), `cli` (`ai_agent_friendly_output`), and `tui`
(theme, palette, `max_content_width`/`height`, `terminal_bell`,
`herdr_notification`, `disable_check_for_update`).

Removed keys still decoded only to warn and ignore: `limits.verify_unblock_ms`,
`limits.escalation_dedup_window_seconds` / `escalation_dedup_jitter_percent`,
`embedding.gpu_layers`, `embedding.max_consecutive_failures`,
`confidence_thresholds.inferred_task_bar`, `llm.auto_act`.

## 11. Concurrency & Durability

Two concerns are kept separate:

1. **Corruption safety** is guaranteed by **SQLite WAL + `busy_timeout` + strict
   transactions**. Under the default engine all processes run on the same
   host/filesystem and open the file directly. Under the `turso` engine the
   DAEMON is the one process holding the (sync) database — the engine allows
   one — and serves it to the TUI, the CLI verbs and the MCP server over a
   unix socket (`internal/store/sqlbridge`); every node-owned row carries a
   per-machine `node_id`, every operational statement is scoped to it, and
   fleet reads return it (`store.TestEveryNodeOwnedStatementIsNodeScoped`).
   Under WAL (sqlite),
   concurrent writers are serialized and readers proceed concurrently. Multiple
   processes writing the same file does **not** corrupt it — no application-level
   command inbox is needed.
2. **Logical correctness** (no lost updates on hot rows) is solved by
   **write-ownership partitioning**:
   - **Daemon-exclusive (hot path):** `signatures` counters/mode, `agent_rate`,
     `error_retries`, `signature_embeddings`, `task_reservations`/`task_handouts`,
     daemon-emitted `audit_log` / `decisions`, and consumed-then-promoted
     `llm_requests`/`llm_decisions`. The daemon is the only writer of the *hot
     path* — the counters and state its read-modify-write depends on — so that
     cycle is race-free. Two narrow, deliberate exceptions exist, and neither
     touches a counter the daemon increments: a front-end may `UpsertSignature` /
     `DeleteSignature` (the operator resetting or deleting a learned rule), and
     may flip an existing `audit_log` row's escalation status via
     `DismissEscalation` / `ResolveEscalation` / `DismissEscalationsBefore`.
   - **Front-end direct (operator-owned):** TOML config/rules, `corrections`
     (including the `sent` flip once an answer is delivered), `llm_retries`,
     `kill_events` — append-only inserts or independent rows.
   - **`mcp` staged:** `llm_decisions` inserts only; the daemon consumes these and
     derives any hot-path effect itself.
   - **`agent_names`** sits outside the partition: insert-if-absent from both
     daemon and front-ends (concurrent inserts converge; renames front-end-owned).

**Propagation without polling.** After a direct/staged write, the writer sends a
**nudge** over the daemon's control socket (`internal/control`); the
daemon reloads TOML and re-reads operator/staged rows — sub-second, no idle poll.
The pause/kill switch is the exception that is *not* nudge-dependent: the daemon
reads the latest `kill_events` row every tick, so a kill halts automation
immediately even if the nudge is delayed.

## 12. Protocol Surfaces

**Herdr (external, consumed).**
- Events (raw socket): `events.subscribe` for agent-status transitions.
- Request/response (raw socket): `pane.list`, and `notification.show` from the
  TUI. Unlike the CLI's fire-and-forget `notification show`, the socket method
  answers `{shown, reason}`, so a toast Herdr declined to paint (`disabled`,
  `rate_limited`, `no_foreground_client`, `busy`) is distinguishable from a
  delivered one and the TUI falls back to the terminal bell. Detected at
  runtime via `HERDR_ENV=1` + `HERDR_SOCKET_PATH`; absent outside Herdr.
- Actions (CLI via `HERDR_BIN_PATH`): `pane send-text` + `pane send-keys enter` for
  a single-line reply (literal keys, so a menu digit selects) and `agent prompt` for
  a multi-line one (pasted as a single message); herdr 0.7.5 removed the older
  `agent send`, which did both, and hap falls back to it only when herdr rejects
  the newer verb. Also `pane read` (`--source
  visible|recent`), `pane get` (cwd/ids), `pane zoom`, `agent list`,
  `notification show`; plus `tab focus`, `workspace list` and `tab list` behind
  the optional `FocusPort`/`LocatorPort`. *(Agent status is driven off the events
  socket, not a `wait agent-status` CLI call.)*

**Daemon control socket (internal).** Unix-domain socket (named pipe on Windows)
in the plugin state dir. Messages: `{ "kind": ... }` — idempotent and debounced.
Four kinds: `reload`, `wake`, `reembed` (rebuild a fresh embedder, clearing the
degraded-failure latch, and re-embed stored signatures), and `capture:<target>`
(re-run the capture pipeline for one agent — the only kind carrying a payload,
encoded in the kind so the one-field protocol stayed backward compatible).
A daemon predating a kind logs and ignores it.

**MCP tool surface (internal, exposed to the LLM agent — `internal/mcpserver`).**
Exactly two tools:
- `get_context(request_id?)` → the staged situation: `situation_type`,
  `agent_type`, options / permission verb, history summary, and (for pre-send
  reviews) an optional `proposed_task` / `proposed_action`.
- `submit_decision(request_id?, recommend_action?, select_options?,
  task_actions?, send_task?, confident_score, rationale)` — writes a `pending`
  `llm_decision` row and nudges
  the daemon, which re-gates it before promoting/acting. **`confident_score`
  (0–100) is required** — the daemon auto-acts only when it meets the operator's
  threshold, else it surfaces the decision for confirmation. Per-situation
  contract (enforced with a tool error so the model self-corrects): menu-bearing
  `approval`/`choice` (incl. multi-tab forms) answer via `select_options`
  (1-based option numbers; **one entry per tab in order, Submit included**; a
  **multi-select** tab takes a nested array of numbers to toggle, e.g.
  `[1, [1, 3], 2]`); menu-less approval/choice and `idle`/`error` answer via
  `recommend_action` literal text. *(A legacy `action` alias for `recommend_action`
  is still accepted.)*
- **Sentinels** (valid `recommend_action` values): `@noop` (do nothing);
  `@next_task:declared` (send the reviewed `proposed_task` verbatim);
  `@proposed_action:send` (send the reviewed learned reply unchanged). Free text
  like "do nothing" is NOT normalized to `@noop`.
- Multi-tab MCQ delivery is one digit keystroke per tab (the form advances
  itself); a length mismatch between the answer series and `tab_count` is rejected
  rather than partially delivered.

**Escalation reason codes** — every rejected/failed path resolves to
**escalate + audit**, never a silent drop. The full set (`domain.EscalateReason`):
`unclassifiable`, `below_threshold`, `variance_guard`, `over_masked`,
`never_auto_match`, `suspected_irreversible`, `rate_limited`, `retry_exhausted`,
`daemon_paused`, `llm_timeout`, `llm_no_submit`, `llm_low_confidence`,
`herdr_unreachable`, `sweep_degraded`, `persistence_failed`, `shadow_mode`, `no_task_source`,
`task_source_exhausted`, `task_source_unusable`, `noop_vs_pending_tasks`, `unfamiliar_options`,
`no_history`, `graduation_pending`, `task_gen_failed`, `llm_retry`.

Two of them are NOTICES ABOUT A QUEUE rather than questions about a screen, and
are raised at most **once per parked episode per agent**
(`domain.LatchedPerParkedEpisode`, `daemon.episodeNoticeRaised`):
`noop_vs_pending_tasks` and `task_source_exhausted`. Both are re-derived from
scratch on every event of a parked spell, and the pending-queue dedup keys on the
pane excerpt — which an agy repaints between every background command — so without
the latch one finished agent mints one row per sweep indefinitely. The latch is
keyed per (agent, reason) because one episode can legitimately raise both in
sequence: an operator reads the exhausted notice, queues work, and the hand-out
proposal that follows must still reach them. It survives a DISMISSAL of its own row
(under full self-prompting `task_source_exhausted` is auto-retired, which empties
the queue the dedup reads) and is cleared only when the episode ends — the agent
works again, its pane is recycled, or it leaves the listing.

## 13. Security & Privacy

- **Single operator, no network auth surface.** The plugin runs as the operator's
  user per Herdr's trust model and adds no listeners beyond the local control
  socket, the MCP stdio channel, and the Herdr socket it consumes.
- **Untrusted pane content.** Pane text is masked during signature generation and
  scanned by never-auto/heuristic controls before any auto-action; MCP arguments
  and control-socket messages are validated and re-gated. Malformed input fails
  safe to escalation.
- **Fully local, no telemetry.** No pane content leaves the machine except to the
  operator-configured local LLM CLI (the embedder is fully local). SQLite/TOML/
  index live in the plugin's config/state dir with normal user permissions; the
  control socket is owner-only; the operator can clear/reset learned and audit
  data (`hap clear-data`). A dedicated no-egress test (`internal/privacy`) asserts
  NFR-007. It allows exactly FIVE outbound paths, all by name and all operator
  opt-in. The third is the `turso` store engine (`internal/store/turso/turso.go`),
  which syncs the WHOLE store with a Turso Cloud database the operator owns so
  several of their machines share one hap view; the default engine is `sqlite`, a
  local file, and the SDK is banned by its own import path because its HTTP is
  done inside the SDK. The fourth is the `libsql` store engine
  (`internal/store/libsql/hrana.go`), which keeps the same WHOLE store on any
  libsql server the operator names (Turso Cloud, a hosted provider, their own
  sqld), syncing a local replica with it by speaking Hrana over HTTP. The fifth is
  `hap chat` between machines (`internal/chatmesh/webrtc/webrtc.go`), which on such a
  shared store sends chat messages, encrypted, straight to the operator's other
  machines, helped by the configured STUN server and optional TURN relay. The other two: the release check (`internal/updatecheck/fetch.go`), which asks GitHub
  for the newest published version, sends nothing about the operator or their
  panes, and is switched off by `[tui] disable_check_for_update`; and the
  `github_gist` task-list backend (`internal/taskstore/gist/gist.go`), which reads
  and writes the checklists of the task sources configured for it — task text
  only — in a gist the operator owns, with a token the operator supplies in
  `[task_source_provider] env_file`. The default provider makes no outbound call —
  `sqlite` for a new install, `local_fs` for one that predates it — so an install
  that never sets one makes neither call beyond the release check. The
  no-egress test bans the GitHub SDK by its own import path as well as
  `net/http`, because it checks DIRECT imports and an adapter naming only the SDK
  would otherwise egress while passing. The TUI drives it in the background at most
  every 6h (a dev/`plugin link` build never checks at all); `hap update` performs
  it on demand, since the operator asked for the upgrade. Every other file
  importing `net/http` still fails the test, and a second test pins the allowlist
  at that single entry.

## 14. Key Design Decisions

- **WAL DB with partitioned write ownership** *(vs. a polling command inbox).*
  SQLite WAL already makes concurrent multi-process writes corruption-safe, so an
  inbox is unnecessary; the real hazard (read-modify-write on hot rows) is solved
  by daemon-exclusive ownership of those rows while front-ends write
  operator-owned data directly. Lower latency, simpler model.
- **Semantic matching that degrades, never blocks** *(added post-spec).* Embedding
  + vector KNN over masked salient content lets a rule learned for one phrasing
  auto-answer a paraphrase, falling back to BM25 then exact hash. SQLite is the
  source of truth; the bleve/FAISS index is a disposable disk cache. Every embed
  call is stall-guarded and latches degraded after repeated failures.
- **Out-of-process embed worker** *(fix for #60).* The llama.cpp engine runs in a
  `hap embed-worker` child so an uncatchable native `SIGABRT` becomes a Go
  transport error instead of crashing the daemon.
- **Staged `llm_requests`/`llm_decisions` promoted by the daemon** *(vs. the `mcp`
  process writing `decisions` directly).* Keeps the LLM submission subject to the
  same confidence + never-auto controls before it becomes authoritative, and keeps
  the daemon the sole writer of learning state.
- **Append-only pause/kill event log** *(vs. a single mutable flag row).* Gives
  the daemon an instant, always-readable current state (latest row per tick) plus
  a full historical audit of every toggle.
- **Control-socket nudge + always-read latest kill row** *(vs. OS signals /
  config-version polling).* Immediate, payload-free reloads with no idle cost;
  safety never depends on nudge delivery.
- **Delay-captured, burst-coalesced events** *(added post-spec).* A per-pane
  `AfterFunc` waits for the agent TUI to paint and coalesces event bursts, so one
  capture per burst is classified against settled content.
- **Adaptive MCQ delivery** *(added post-spec).* Because a digit commits on plain
  option lists but only moves the caret on preview forms, delivery presses the
  digit, re-reads, and presses Enter only if the answer didn't commit — never a
  blind keystroke series.
- **MCP-mediated LLM contract** *(vs. JSON-over-stdout).* Agent-native: the model
  calls `submit_decision`/`get_context`, stdout is captured for audit only, and
  the submission is re-gated so the LLM never bypasses safety controls.
- **Deterministic TOML classification manifests** *(vs. an LLM classifier).*
  Transparent, golden-testable, zero-dependency; the LLM assists decisions only.
- **Layered pure decision core with ports/adapters + optional interfaces.**
  Satisfies the Herdr-agnostic pure-core rule and lets optional host capabilities
  degrade gracefully without breaking every fake.

## 15. Testing Strategy (architecture-level)

- **Unit (mandatory):** the pure decision core — confidence math,
  threshold/graduation/reset, per-situation resolvers — table-driven.
- **Golden:** classifier + signature normalization over recorded pane transcripts
  (all situation types), incl. volatile-token masking and guard trips
  (`internal/classify/testdata`).
- **Safety-invariant (mandatory, non-negotiable):** never-auto patterns block the
  maintained corpus (CI-enforced); the kill switch halts all action on the next
  tick even without a nudge; the confidence gate blocks low-confidence auto-acts;
  the suspected-irreversible heuristic escalates unmatched destructive prompts;
  the error retry ceiling forces escalation on exhaustion.
- **Concurrency:** WAL under concurrent daemon + front-end + `mcp` writes shows no
  lost updates on partitioned ownership; nudge-driven reload propagates within
  budget; the latest kill event is honored under a delayed nudge.
- **Semantic:** with the real MiniLM model + FAISS index, a rule learned for one
  approval auto-answers a paraphrase (cosine ≥ 0.90) and leaves an unrelated one
  alone; degraded-latch and BM25/exact-hash fallbacks are exercised. Model-gated
  cases skip when the GGUF is absent.
- **Integration:** the full monitor → decide → act loop against a faked Herdr
  (`internal/fakeherdr`), plus MCP staging → re-gating → promotion and
  timeout → escalate, plus per-adapter panic injection. A separate
  `test/integration/` suite (build-tagged) drives a **real** herdr and optionally
  a real Claude CLI, skipping when a dependency is absent.
- **Portability:** build + integration suite on Linux and macOS; the control
  channel abstracts Unix socket vs. named pipe so a Windows build stays achievable.

## Appendix A — Requirements Reference (FR / NFR / DR / IR)

The requirement ids below are referenced throughout this document and in code
comments. They are preserved here from the original requirements spec (now
consolidated into this doc). Success criteria (SC-1…8) are called out inline in
the sections they gate.

### Functional Requirements

| Id | Title | Requirement (the plugin SHALL…) |
|---|---|---|
| **FR-001** | Continuous herd monitoring | Continuously monitor all agent sessions and react to agent-status transitions without polling; the monitored set updates automatically as agents start/stop. |
| **FR-002** | Situation classification | Classify each attention-requiring transition into exactly one of the four in-scope situations, or `unclassifiable` (which triggers escalation). |
| **FR-003** | Situation signature generation | Derive a stable signature retaining situation type, agent type, and salient content (option set, or permission verb + option set), masking volatile tokens, scoped per agent type. |
| **FR-003a** | Signature collision / over-generalization guard | Escalate over-general signatures (high decision variance) until disambiguated, and treat over-masked prompts as `unclassifiable` rather than matching on a degenerate signature. |
| **FR-004** | Shadow-mode observation | In shadow mode for a signature, present a suggested action and record the operator's confirmation or correction as a learning event. |
| **FR-005** | Confidence computation | Compute confidence as a recency-weighted agreement ratio over a signature's decisions; an operator confirmation weighs more than a passive auto-send or aging vote (configurable, default 2×). |
| **FR-006** | Shadow-to-autonomous graduation | Graduate a signature to autonomous only when BOTH N consecutive consistent confirmations (`learning.graduation_n`, default 1) AND confidence above the applicable threshold hold. |
| **FR-007** | Permanent graduation; operator reset | Keep graduation permanent (a correction is recorded but never auto-demotes); the only path back to shadow is an explicit operator reset, which zeroes the count and stamps a decision-id floor excluding pre-reset decisions from confidence/graduation. |
| **FR-008** | Confidence-gated autonomous action | Auto-execute the learned action only when confidence exceeds the per-situation threshold and no safety control blocks; otherwise escalate. |
| **FR-009** | Per-situation-type thresholds | Support a distinct, operator-configurable (TOML) confidence threshold per situation type (idle, approval, choice, error). |
| **FR-010** | Hybrid decision with LLM fallback | Optionally consult a configured local LLM/agent CLI when no confident rule applies; any LLM-derived action is re-gated by the confidence gate + safety controls, and on LLM unavailability escalate. |
| **FR-011** | Idle / finished behavior | Prompt the next task via (1) operator-declared task source, else (2) an explicit structured pane-history todo gated by the minimum-agreement floor; if neither is sufficiently confident, escalate — never synthesize an arbitrary "continue". A source may opt into `enable_auto_send_task_when_idle`, which re-drives agents idle past a one-minute threshold on the periodic sweep (same pipeline, same SAFETY gates). That opt-in also exempts its declared tasks from the two LEARNING gates — shadow mode and the confidence threshold — and resolves them ahead of any learned-noop precedence: the flag is an operator instruction about a queue, a learned action is an inference about a screen, and since every idle screen mints its own signature, per-signature graduation would mean the feature never delivers unattended at all. The kill switch, variance guard, rate ceilings, suspected-irreversible heuristic, never-auto patterns and per-agent disable all still apply; sources without the flag are unchanged. A source may additionally opt into `enable_llm_review_before_auto_send`, a pre-DELIVERY filter on every task the daemon itself sends (idle poll, or a learned autonomous rule resolving to the declared task — never a manual `hap task send`): the LLM sees the live pane and the whole addressable checklist and submits, in ONE `submit_decision`, an ordered series of list edits (done/delete/edit/move/add) plus the REFERENCE of the task to deliver once they apply. Edits, task resolution and the `[-]` reservation all happen inside one locked read-modify-write, so a position captured before the edits can never address the wrong line; anything invalid discards the whole submission and leaves the file byte-identical. It NEVER escalates — an unusable review, one below `auto_act_confidence_threshold`, or a reviewed task tripping the FR-015 re-gates all deliver the original task unchanged — which is what lets it compose with `enable_auto_send_task_when_idle`; the two were formerly exclusive because an escalating review silently barred its own agent from the poll, back when ANY pending escalation did so. Every outcome is audited under its own trigger with before/after text); agents matched by one source are paired with distinct pending items and the delivered item is reserved `[-]` at send time, so a task never reaches two agents. Each hand-out is recorded in a durable ledger and confirmed only when herdr reports that agent WORKING (a successful send proves only that herdr accepted the keystrokes); an unconfirmed hand-out whose agent is parked again past a two-minute grace is returned to `[ ]` and re-offered, so a sweep never depends on a past send. Only a `[-]` the daemon itself reserved may be released, and an item handed out three times without ever being started is left `[-]` and escalated rather than resent forever. A pending escalation does NOT bar an agent from the poll: it is a question about what to answer on screen, not a verdict on whether the agent can take its next task, and gating on one deadlocks the feature against itself since the pending task is what raises `noop_vs_pending_tasks`. The bound on an undeliverable task is per ITEM instead — a send herdr refuses records no reservation (so the reclaim ceiling can never age it), and is therefore counted at the send site; at the same three-attempt ceiling the rollback is skipped, leaving the item `[-]` and escalating. Because the poll deliberately re-drives a parked pane every sweep, an agent whose episodes keep not sending is re-driven on a widening interval (1, 2, 4 … capped at 15m), reset by any delivered send — a delay, never a bench. |
| **FR-012** | Approval / permission behavior | Select the learned yes/no response when confident and not blocked by the never-auto allowlist. |
| **FR-013** | Multiple-choice behavior | Select the learned option matching the choice signature; if the option set is unfamiliar, escalate. |
| **FR-014** | Error / retry behavior | Choose the learned retry/skip/escalate action, bounded to a max of 2 automated retries per error signature, after which force escalation. |
| **FR-015** | Never-auto allowlist | Escalate any situation whose prompt content matches a never-auto (irreversible-op) allowlist entry, regardless of confidence or mode; never auto-execute it. |
| **FR-016** | Allowlist seeding, extension & coverage safety | Ship a corpus-validated seed allowlist, allow operator extension via TOML regex/keyword patterns, and bias toward escalation on destructive-looking prompts that match no pattern (suspected-irreversible heuristic). |
| **FR-017** | Global pause / kill switch | Provide a global pause/kill switch (TUI + CLI) that instantly halts all automated prompting across the herd within a small bounded delay. |
| **FR-018** | Escalation on uncertainty | Take no action and notify the operator whenever a situation is unclassifiable, below threshold, guard-tripped, suspected-irreversible, or otherwise ineligible for autonomous action. |
| **FR-018a** | Auto-accept of aged escalations | Optionally (`[escalations.auto_accept]`, **default off**) deliver a pending escalation's own suggestion once it has waited past a per-situation-type threshold (default 5m for approval/choice/error; idle and unclassifiable disabled), so an absent operator does not leave every gated-but-answered agent blocked. Runs as a pass on the existing 1-minute sweep, at most ONE escalation per agent per tick, and gated at FIRE time on: the kill switch and per-agent pause/disable; the agent being present and parked (`blocked`/`idle`/`done`); and the live pane still presenting the SAME situation — re-read, re-classified under the escalated situation's own mode, and compared via `domain.SignatureHeldStill` against the `SignatureResult` persisted on the audit row, reusing `staleDeferredSendJitterPercent` unchanged. A guard that cannot be EVALUATED (unreadable pane, unobtainable listing) is transient and retires nothing, however long the outage. `never_auto_match` and `suspected_irreversible` are excluded in code with no config override (preserving FR-015), as are `retry_exhausted` and `rate_limited` (a ceiling verdict means automation has already acted as often as it may — preserving FR-014/FR-019); an unparseable `[reason]` tag, an absent suggestion, a generated-task suggestion, a `@noop` sentinel, and a missing baseline all fail closed. A staleness comparison over an UNSTRUCTURED (pane-tail) salient is treated as unevaluable rather than negative, because the baseline was minted from a consuming `--source recent` read while the guard re-reads `--source visible`: such rows are neither delivered nor dismissed. The row is CLAIMED (`auto_accepting`) before delivery so a concurrent operator confirm cannot double-send, finalized as `auto_accepted`, and — deliberately — **no `CorrectionRecord` is written**, so an automatic acceptance contributes no confidence and no graduation progress (FR-005/FR-006 are untouched by it). Abandoned claims are reclaimed at startup. Delivery failures are retried a bounded number of times, then the escalation is dismissed with a recorded reason. Auto-accepts are NOT counted against the FR-019 ceilings, and the irreversible re-scan is deliberately not re-run at fire time (both accepted trade-offs). |
| **FR-019** | Runaway-loop guard | Bound automated prompting per agent to ≤ `max_consecutive_auto_prompts` consecutive auto-prompts without intervening human interaction AND ≤ `max_auto_prompts_per_minute` per minute (defaults 50 and 10); on either ceiling, pause automation for that agent and escalate. Unattended `enable_auto_send_task_when_idle` hand-outs are exempt from the consecutive counter and defer (never pause) on the per-minute ceiling. The whole guard — both ceilings AND the pause they set — is exempt while full self-prompting is active with `honour_limits = false` (`domain.RateLimits.Inert`), which is the operator explicitly granting blanket unattended autonomy; `honour_limits = true` restores it and additionally checks the ceilings BEFORE each delivery. |
| **FR-020** | Full audit log | Record every automated decision and escalation with its trigger, situation type, chosen action (or escalation), confidence, rationale (rule/LLM), and timestamp. |
| **FR-021** | Post-hoc correction | Let the operator review the audit log and correct any past automated decision, feeding the correction back into learning (per FR-007) and recording it in the audit trail. A correction may ADDITIONALLY be taught to the agent itself: when `llm.learn_from_user_command` is configured, an operator answer that DIFFERS from the suggestion (never a confirmation — there is no lesson when hap was right) runs a one-shot CLI in the agent's own working directory, asking it to record the lesson in that project's memory file (`CLAUDE.md`/`AGENTS.md`). This is complementary to, not a replacement for, the statistical learning above: FR-007 learning is keyed on the signature of ONE screen, while a memory-file lesson survives a screen that hashes differently and survives the agent process. The run is deliberately outside every decision path — it reads and writes no rule, sends nothing to a pane, and can never escalate; it fires only AFTER the correction is committed (so a broken CLI cannot cost the operator their correction, and a retried correction still runs it exactly once), obeys the kill switch, and is limited to one in-flight run per agent. NOTHING is parsed out of the CLI's reply — hap takes no decision from it, so the prompt needs no sentinel and no output shape; the reply is captured verbatim (stdout and stderr, labelled) on the run's own audit row purely so the operator can read what happened. Both outcomes are recorded under that trigger, and a FAILED run is re-runnable by the operator (`l` on its Audit-tab detail row): the row stores the pane excerpt, suggestion and correction so the retry rebuilds the request from it, while the working directory is re-resolved live rather than reused. A retry is refused when the agent's pane is gone or now hosts a different agent TYPE (the only pane-recycle signal an audit row affords, since it carries no terminal_id), and dropped with an operator notice while automation is paused — holding it would spawn a file-editing CLI on resume, long after the key was pressed. Only a run still in flight for that agent leaves the request queued for the next sweep. No command template has a `_start` variant any more: the whole first-interaction family (`llm.command_start`, `llm.task_generate_command_start` and their `_env`/`_env_file` companions) was removed, so one template serves every interaction. |
| **FR-022** | Equivalent TUI and CLI | Expose a TUI (Herdr pane) and a CLI with identical functionality; mutations from either surface propagate promptly to the running daemon. |
| **FR-023** | Herdr unreachable | If the Herdr socket/CLI is unreachable or a pane read fails, take no automated action, log the condition, and reconnect with backoff. |
| **FR-024** | Persistence failure | If writing the audit/history/config store fails, do not proceed to auto-act and surface the failure via notification. |

### Non-Functional Requirements

| Id | Title | Target (the plugin SHALL…) |
|---|---|---|
| **NFR-001** | Decision latency | Reach a decision within p95 ≤ 1 s on the rules-only path (LLM fallback excluded — governed by its own timeout; the embed call is stall-guarded to 2 s warm). |
| **NFR-002** | Supported herd size | Sustain the NFR-001 latency budget while monitoring up to **25 concurrent agents** on a typical workstation. |
| **NFR-003** | Low idle overhead | Impose near-zero CPU when idle and small steady-state memory, so it runs continuously alongside the herd. |
| **NFR-004** | Fail-safe reliability | Never crash a pane or the herd; handle every error (escalate/log) with zero unhandled daemon panics — native embedder crashes are isolated in a child process. |
| **NFR-005** | Auditability completeness | Represent 100% of automated decisions and escalations in the audit log (1:1 action-to-record ratio); no autonomous action without a corresponding record. |
| **NFR-005a** | Allowlist corpus regression | Maintain and CI-regression-test the irreversible-op corpus so seed patterns match 100% of it; a corpus miss fails the build. |
| **NFR-006** | LLM fallback timeout | Bound LLM consultation by a configurable timeout; on timeout / missing / unparseable output, fail safe and escalate. |
| **NFR-007** | Privacy / no telemetry | Keep all data local; make no outbound calls beyond the Herdr socket, the configured local LLM CLI, the opt-out GitHub release check (`internal/updatecheck`, version numbers only), and — only when the operator explicitly selects them — three opt-in remotes the operator owns: a remote task-list storage provider's API, carrying the task text of the sources configured for it and nothing else; and, under `[database] engine = "turso"` or `"libsql"`, the operator's own Turso Cloud database or libsql server, which then holds the WHOLE store (agents, escalations with pane excerpts, audit, learned rules) so several of the operator's machines share one view. With `chat.enabled` on such a shared store, chat messages go encrypted from machine to machine, helped by the configured STUN and TURN servers. The default posture is fully local: the default provider (`database`, hap's own database) and the default engine (`sqlite`, a local file) both stay on the machine, and so does the `local_fs` provider an older install is pinned to. Emit no telemetry. |
| **NFR-008** | Portability | Run on Linux and macOS, avoiding design that precludes a future Windows build. |
| **NFR-009** | Control-mutation propagation | Reflect a control mutation (esp. pause/kill) issued from TUI/CLI in daemon behavior within a small bounded delay (target ≤ 1 s). |

### Data Requirements

| Id | Title | Requirement (the plugin SHALL…) |
|---|---|---|
| **DR-001** | Learned decision history | Persist decision records: signature, situation type, agent type, chosen/corrected action, source (operator/rule/LLM), confidence at decision time, consecutive-confirmation count, and timestamp. |
| **DR-002** | Audit log | Persist an append-only audit trail of every automated decision and escalation with the FR-020 fields. Every decision-pipeline row (status `auto` as well as `escalated`) also persists its full `SignatureResult` — the never-remapped content hash, the masked salient, the over-mask verdict, and the salient window used — as the baseline a later staleness comparison needs (FR-018a). Written at insert time so a row demoted by `EscalateAudit` already carries it; additive, never backfilled, and an empty `sig_raw` means "no baseline", which every consumer treats as fail-closed. |
| **DR-003** | Rules & configuration | Persist operator-editable config: per-situation thresholds (+ minimum-agreement floor), graduation N, never-auto patterns, per-agent/workspace task-source references, LLM CLI config + timeout, rate/consecutive ceilings, and pause/kill state — in hand-editable form. |
| **DR-004** | Data locality & retention | Keep all persisted data on the operator's machine by default; allow the operator to clear/reset learned history and audit data; no pane content leaves the machine except, when configured, to the local LLM CLI — or, when the operator selects the `turso` or `libsql` engine, to the Turso Cloud database or libsql server they own, which then IS the store for every machine they point at it. |
| **DR-005** | Correction lineage | Record corrections so the relationship between an original automated decision and its correction is preserved for audit. |

### Integration Requirements

| Id | Title | Requirement (the plugin SHALL…) |
|---|---|---|
| **IR-001** | Herdr event subscription | Subscribe to Herdr agent-status transition events (raw socket `events.subscribe`) to drive monitoring without polling. |
| **IR-002** | Herdr control actions | Send prompts/responses to agents and read pane content via Herdr's documented CLI commands (`pane send-text`, `agent prompt`, `pane read`, `pane get`, `pane send-keys`, `pane zoom`, `agent list`, `notification show`, and — behind optional ports — `tab focus`, `workspace list`, `tab list`). |
| **IR-003** | Herdr notifications | Surface escalations and critical failures via Herdr notifications in addition to the TUI. Both front-ends prefer the socket method (`notification.show`), which reports whether the toast was actually displayed; the CLI (`notification show`) is the transport-failure fallback only, because it exits 0 whether or not a toast was painted. The TUI acts on the report by falling back to the terminal bell; the daemon, having no second channel, records it — an escalation Herdr declined to paint means the operator was never interrupted, and the log says so. A toast Herdr *answered and declined* is never retried through the CLI (same Herdr, same verdict); an unreported delivery is recorded as unknown rather than claimed. |
| **IR-004** | Herdr plugin manifest | Package as a Herdr plugin declaring id/version, pinned `min_herdr_version`, the TUI pane command, event hooks, and build steps in `herdr-plugin.toml`. |
| **IR-005** | Local LLM CLI | Integrate an optional, operator-configured local LLM/agent CLI for the hybrid decision fallback, treating its absence or failure as an escalation trigger. The same adapter carries three further optional templates, each its own capability interface the caller type-asserts and degrades without: idle task generation (FR-011), the pre-delivery action review (FR-010), and the learn-from-correction run (FR-021). Only the consult fallback stages an MCP round-trip; the other three read the CLI's stdout. The learn run is the only one that spawns in the AGENT's working directory rather than the daemon's — refusing to run at all when that directory cannot be resolved, since a fallback would point a file-editing CLI at an unrelated project — and the only one whose output is never interpreted: empty is a success, and the text is carried to the audit row for the operator rather than parsed for a decision. |

