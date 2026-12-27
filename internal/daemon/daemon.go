// Package daemon runs the monitor loop: subscribe → classify → signature →
// decide (gate + safety) → act | escalate → log. The decision core stays
// pure; this package owns all side effects behind ports and is the
// exclusive writer of hot-path rows (signatures, agent_rate, error_retries,
// decisions, daemon audit records).
package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/0xGosu/herdr-auto-pilot/internal/buildinfo"
	"github.com/0xGosu/herdr-auto-pilot/internal/chatmesh"
	"github.com/0xGosu/herdr-auto-pilot/internal/classify"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/embedder"
	"github.com/0xGosu/herdr-auto-pilot/internal/logging"
	"github.com/0xGosu/herdr-auto-pilot/internal/match"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/selfpath"
	"github.com/0xGosu/herdr-auto-pilot/internal/taskstore"
	"github.com/0xGosu/herdr-auto-pilot/internal/verifyunblock"
)

// unblockCheckDelay is fixed rather than operator-configurable: post-action
// delivery verification should behave consistently across installations.
const unblockCheckDelay = time.Second

// handoffRetryInterval paces retries after a failed upgrade handoff
// (checkOwnBinary). Long enough that a repeatedly-failing spawn cannot storm,
// short enough that a successor which was still being written when we first
// tried is picked up while the operator is still watching.
const handoffRetryInterval = time.Minute

// Options configures a Daemon.
type Options struct {
	ConfigPath        string
	ControlSocketPath string
	Store             ports.StorePort
	Herdr             ports.HerdrPort
	Events            ports.EventPort
	// Stream is the machine-local orchestrator event log (`hap stream
	// orchestrator`). nil records nothing.
	Stream ports.StreamLog
	// Chat is this machine's chat messages (`hap chat`). nil is no chat.
	Chat ports.ChatLog
	// ChatTransport connects this machine's chat to other machines sharing the
	// database. nil keeps chat on this machine.
	ChatTransport ports.PeerTransport
	Notify        ports.NotifyPort
	LLM           ports.LLMPort
	// LLMFactory, when set, rebuilds the LLM port from the freshly loaded
	// config on every reload so llm.command/timeout edits apply live. It
	// takes precedence over the static LLM field.
	LLMFactory func(cfg config.Config) ports.LLMPort
	// Embedder turns salient text into vectors for semantic signature
	// matching (nil = text/exact matching only).
	Embedder ports.EmbedderPort
	// EmbedderFactory, when set, rebuilds the embedder from freshly loaded
	// config whenever the [embedding] section changes. Takes precedence
	// over the static Embedder field.
	EmbedderFactory func(cfg config.Config) ports.EmbedderPort
	// MatchIndexDir is where the disposable bleve match index lives
	// (typically <state>/match-index). Empty disables semantic matching.
	MatchIndexDir string
	// StateDir is where the daemon writes its heartbeat/health record
	// (daemonhealth). Empty disables health writing (tests that don't care).
	StateDir string
	Clock    ports.Clock
	// ReadTaskFile reads a declared task source's checklist, addressed by its
	// LOCATOR — a canonical filesystem path, or a scheme'd string like
	// "gist://<id>/<file>". In prod it dispatches through TaskStoreFactory's
	// registry on the locator's scheme.
	ReadTaskFile func(locator string) ([]byte, error)
	// MutateTaskFile applies one locked read-modify-write to a declared task
	// source's checklist. The daemon only writes on the auto-send-when-idle
	// path, where the delivered item must be reserved "[-]" so it is never
	// handed to a second agent.
	MutateTaskFile func(locator string, fn func(content string) (string, error)) error
	// TaskStoreFactory rebuilds the task-store registry from freshly loaded
	// config whenever [task_source_provider] or a source's own provider
	// changes, mirroring LLMFactory/EmbedderFactory. Registry construction does
	// no I/O, so a reload can swap it atomically without ever holding a
	// half-built one.
	TaskStoreFactory func(cfg config.Config) *taskstore.Registry
	// AcceptGeneratedTask accepts an idle escalation whose suggestion is an
	// LLM-GENERATED task: it writes the agent's checklist, registers the task
	// source, and (when send) hands the first task over. It must NOT touch the
	// audit row's status or write a correction — the caller owns that
	// lifecycle, having already claimed the row.
	//
	// screen is called with the EXACT outbound prompt immediately before the
	// send, and a non-nil return refuses it. The safety rules live with the
	// daemon while the rendered bytes are only knowable here — the target
	// source's own next_task_template, its resolved path and index all go into
	// the prompt — so the check is handed down rather than approximated up
	// front. Same shape as the pre-delivery task review's `safe` closure.
	//
	// Optional. nil means the capability was never wired, and full
	// self-prompting leaves such escalations for the operator exactly as it
	// does today. Supplied by cmd/hap from the front-end App, which is where
	// the checklist/task-source code lives.
	AcceptGeneratedTask func(ctx context.Context, auditID int64, send bool,
		host ports.TaskSendHost, screen func(string) error) error
	// ConfirmGeneratedTask is an OPERATOR's confirm of the same suggestion,
	// executed here because every step of it is node-local — the herd the pane
	// id is matched against, the agent_names row, the checklist, and the
	// [[task_sources]] entry in a config.toml that never enters the shared
	// database. It reaches this daemon as an accept_generated_task row, so an
	// operator can answer from any machine in the fleet.
	//
	// Unlike AcceptGeneratedTask it DOES resolve the escalation and DOES write
	// the correction: an operator's decision is a learning event however far
	// away they typed it. author is the operator, carried on the queued row,
	// because the App behind this seam is authored "daemon".
	//
	// Optional. nil means the capability was never wired, and the action is
	// refused with errActionUnsupported rather than silently reported done.
	//
	// screen is nil for an operator (their confirm is the gate) and the
	// daemon's outbound screen for the orchestrator (an LLM's confirm is not).
	ConfirmGeneratedTask func(ctx context.Context, auditID int64, send bool,
		author string, host ports.TaskSendHost, screen func(string) error) error
	// SendTask hands one checklist item an operator picked to a live agent's
	// pane, rendered through that source's own next-task template. It reaches
	// this daemon as a send_task row, so an operator can hand out a task on any
	// machine in the fleet.
	//
	// The payload carries only the list and the item; the agent, its type, its
	// short name and the pane access are resolved HERE and passed in, because
	// each is node-local and the operator's process cannot answer any of them
	// for another machine.
	//
	// Optional. nil means the capability was never wired, and the action is
	// refused with errActionUnsupported rather than silently reported done.
	//
	// screen, when non-nil, is applied to the exact rendered prompt before it
	// is sent — nil for an operator, the outbound screen for the orchestrator.
	SendTask func(ctx context.Context, p domain.SendTaskPayload,
		agentID, agentType, agentName string, host ports.TaskSendHost, screen func(string) error) error
	// DisableFSP switches full self-prompting off in config.toml and records
	// the toggle in the automation history. Called when a [limits] ceiling is
	// reached and full_self_prompting.honour_limits is set.
	//
	// Optional. nil means the mode can only be stood down in memory, for this
	// daemon's lifetime.
	DisableFSP func(ctx context.Context, reason string) error
	// PaneReadLines is how much recent pane content classification sees.
	PaneReadLines int
	// ResolveSelf returns the path of a live hap binary (selfpath.Resolve in
	// prod). The daemon compares it against the binary it started from to
	// notice a plugin upgrade that replaced it underneath.
	ResolveSelf func() (string, error)
	// HandOff starts a replacement daemon from the given binary, when this
	// daemon's own binary has been replaced (a detached `daemon --ensure`
	// spawn in prod). It is called at most once successfully — after that
	// this daemon exits — but a failed attempt is retried on a later
	// heartbeat, so it must be safe to call more than once. A nil HandOff
	// leaves this daemon running and only flags health.
	HandOff func(exePath string) error
	// NodeLabel is what other machines sharing the store see this node as.
	// Empty means the hostname.
	NodeLabel string
	// SyncEvents, when set, is signalled by the store's sync loop after a pull
	// brought in rows from other nodes. The daemon drains its queues on it —
	// an action another machine's operator filed for one of this node's agents
	// arrives this way, and no control-socket nudge can reach across machines.
	// A nil channel never fires, which is the single-machine case. When
	// FleetSync is set and this is nil, New creates the channel the fleet
	// sync loop signals.
	SyncEvents <-chan struct{}
	// FleetSync is the shared database's sync engine (turso or libsql). nil
	// under the local engine: no loop runs and nothing here changes.
	FleetSync ports.FleetSyncPort
	// FleetEngine names the shared engine behind FleetSync ("turso" or
	// "libsql") for the health record. "" reads as turso.
	FleetEngine string
	// FleetSyncInterval paces pulls (0 = 15s).
	FleetSyncInterval time.Duration
	// FleetWrites is signalled by the store after a committed write; the sync
	// loop debounces a push on it. nil means no push-on-write.
	FleetWrites <-chan struct{}
	// RestartSelf ORDERS a fresh daemon process running the same binary, used
	// when the fleet sync engine has wedged in a way only a new process clears
	// — the observed case is macOS's Security framework failing every TLS
	// handshake until the daemon is restarted, which leaves this node silently
	// isolated from the shared database.
	//
	// In prod it is a detached `daemon --restart`, and the flag is the whole
	// reason this is a SEPARATE seam from HandOff rather than a second caller
	// of it. HandOff spawns `--ensure` because its successor is a DIFFERENT
	// binary; `--ensure` here would bow out, since EnsureFresh returns doing
	// nothing when the running holder already matches the version and path it
	// would start. Nil disables the recovery entirely — what every front end
	// and every test that has not opted in gets — so nothing spawns a daemon
	// by accident.
	//
	// It follows that this seam does NOT end the daemon, and that is where it
	// parts company with HandOff: the command it spawns is what stops this
	// process, so Run keeps going until that signal arrives (exiting early
	// would only widen the window in which the herd has no monitor, since
	// `--restart` waits for the lock to release before starting). The caller
	// latches instead — see checkFleetSyncWedged — and a failed attempt is
	// retried on a later heartbeat, so this must be safe to call more than
	// once.
	RestartSelf func(reason string) error
}

// Daemon is the monitor/decide/act loop.
type Daemon struct {
	opt Options
	// verifyUnblockDelay is initialized from unblockCheckDelay. Tests in this
	// package shorten it to keep asynchronous verification coverage fast.
	verifyUnblockDelay time.Duration
	// agyHandoutSettle is initialized from agyHandoutSettleDelay. Tests in this
	// package shorten it for the same reason.
	agyHandoutSettle time.Duration
	// started is closed once Run's startup passes are over and it is about to
	// serve events. The control socket comes up well before that, so a test that
	// took the socket for "ready" had its agent handled twice: by the startup
	// reconcile and by its own event.
	started chan struct{}

	// exePath is the binary this daemon started from, resolved once at Run
	// before anything can replace it, and never written again — so the
	// heartbeat's check needs no lock. binaryReplaced latches when that file
	// is gone and the takeover could not happen; handedOff latches once a
	// successor IS starting; lastHandoff (unix nanos) paces retries after a
	// failed attempt. See checkOwnBinary.
	exePath        string
	binaryReplaced atomic.Bool
	handedOff      atomic.Bool
	lastHandoff    atomic.Int64

	// lastFleetRecovery (unix nanos) paces retries after a recovery restart
	// whose SPAWN failed, and fleetRecoveryDeclined latches the one-line
	// explanation for an isolated node whose fault a restart cannot fix — so
	// it is said once per outage rather than on every heartbeat. handedOff is
	// shared with the binary-replacement handover, which is what stops the two
	// from ever both spawning a successor. See checkFleetSyncWedged.
	lastFleetRecovery     atomic.Int64
	fleetRecoveryDeclined atomic.Bool
	// fleetRecoveryOrdered latches once a restart has been ORDERED. It is a
	// separate latch from handedOff because the two mean different things: a
	// handoff is this process stepping aside for a successor it started,
	// whereas the sync recovery spawns `hap daemon --restart`, which STOPS
	// this process on its way to starting one — so this daemon keeps the herd
	// until the signal lands, and must only avoid ordering a second restart in
	// the beats between.
	fleetRecoveryOrdered atomic.Bool

	mu        sync.RWMutex
	cfg       config.Config
	neverAuto *domain.NeverAutoList
	// neverAutoActions screens the ANSWER hap is about to send, never the screen
	// it is answering. Kept apart from neverAuto because one list cannot serve
	// both: a menu that prints its dangerous option on every prompt makes a
	// situation-side rule fire every time (see config.Safety.NeverAutoActionRules).
	neverAutoActions *domain.NeverAutoActionList
	classifier       *classify.Classifier
	llm              ports.LLMPort
	embedder         ports.EmbedderPort

	// matcher is the semantic match index; semanticReady gates resolution
	// until the background initSemantic has populated it. semanticGen
	// invalidates in-flight initSemantic runs superseded by a newer reload,
	// so a slow old run can never rebuild the index from stale rows or
	// re-enable matching the operator just disabled.
	matcher       *match.Matcher
	semanticReady atomic.Bool
	semanticGen   atomic.Int64

	// builtKnowledge is the signature_embeddings digest the PUBLISHED index was
	// built from ("" = unknown, so the next refresh rebuilds). It lets
	// RefreshKnowledge skip a rebuild when a fleet pull moved nothing the index
	// reads — under turso nearly every pull reports a change (heartbeats,
	// roster), and rebuilding on each one kept an idle node at ~20% CPU.
	// knowledgeMu makes "the generation is still ours" and the write ONE step,
	// and pairs reloadEmbedder's clear with its generation bump, so a
	// superseded run can never record a digest over a newer run's index.
	knowledgeMu    sync.Mutex
	builtKnowledge string

	// taskSnapshots caches REMOTE task lists so the main select loop never
	// waits on a network read (see taskcache.go). A local store is never
	// cached — it reads through exactly as it always has.
	taskSnapshots map[string]taskSnapshot

	// taskReclaimResults carries an off-loop stranded-task release back to the
	// loop, where its ledger row, claim and audit row are settled.
	taskReclaimResults chan taskReclaimOutcome

	// testTaskStore overrides backend resolution. Only tests set it, so the
	// cache can be exercised against a fake without standing up a registry and
	// a config; production always goes through d.stores.
	testTaskStore func(locator string) (ports.TaskStore, error)

	// stores resolves a task source to the backend serving its checklist.
	// Swapped wholesale on reload (guarded by mu, like cfg/llm/classifier)
	// so a provider change takes effect without restarting the daemon.
	stores *taskstore.Registry

	transitions           chan domain.AgentTransition
	nudges                chan control.Kind
	llmResults            chan llmOutcome
	actionReviewResults   chan actionReviewOutcome
	rerankResults         chan rerankOutcome
	taskListReviewResults chan taskListReviewOutcome
	taskGenResults        chan taskGenOutcome
	sweepResults          chan sweepOutcome
	learnResults          chan learnOutcome
	// delayedTr re-enters attention transitions whose capture delay has
	// elapsed; the pane read happens back on the main loop, like every
	// other pipeline entry point.
	delayedTr chan domain.AgentTransition

	// pendingCapture coalesces attention-event bursts per pane: one timer
	// per pane, latest event wins, exactly one capture fires per burst.
	// captureStarted marks panes whose first capture has fired, so later
	// events use the shorter event delay. Both guarded by mu.
	pendingCapture map[string]*captureEntry
	captureStarted map[string]bool

	// episodeHandled dedupes the subscribe-time reconcile (#49): a pane whose
	// current parked episode (blocked/idle/done) has already been surfaced
	// through the pipeline is not re-driven on every 60s sweep. Cleared on the
	// agent's next real "working" transition (genuine progress = new episode).
	// Guarded by mu.
	episodeHandled map[string]bool

	// followUpRecaptures counts, per pane, the captures the post-action
	// self-check scheduled for a Claude prompt drawn in place of the one just
	// answered (followUpPromptStanding). Cleared with episodeHandled — on the
	// agent's next "working" transition, and when the pane is recycled — so it
	// bounds one blocked stretch, never the pane's lifetime. Guarded by mu.
	followUpRecaptures map[string]int

	// captureGen counts, per pane, every cancelCapture. A capture decided OFF
	// the select loop (followUpPromptStanding) snapshots it before looking and
	// is installed only if it has not moved (scheduleCaptureIf), so a "working"
	// transition handled while it looked voids it instead of being outlived by
	// it. Monotonic; guarded by mu.
	captureGen map[string]uint64

	// learnInFlight marks agents with a learn-from-correction run outstanding,
	// so a burst of corrections cannot stack CLI subprocesses on one agent.
	// Corrections are human-paced, so this only ever guards a burst (a batch
	// resolve, or a backlog drained at daemon start). Cleared when the outcome
	// lands. Keyed by agentID (== paneID); guarded by mu.
	//
	// It deliberately does NOT use the llm_requests pending guard the consult
	// and generate-task paths share: that guard exists to stop two runs
	// competing to act on one PANE, and a learn run never touches the pane. If
	// it consumed that guard, a consult in flight would silently discard the
	// operator's lesson.
	learnInFlight map[string]bool

	// configured flips after the first successful reload so reloadEmbedder
	// can tell first load from a config change.
	configured bool

	// lastAutoSend tracks our own sends so a subsequent "working"
	// transition is attributed to automation, not the human. lastAutoNoop
	// does the same for noop decisions: nothing was sent, but a
	// self-flapping agent resuming right after a noop is not human
	// interaction — without this marker every flap would reset the runaway
	// counter and a noop rule could fire silently forever (D3).
	lastAutoSend map[string]time.Time
	lastAutoNoop map[string]time.Time

	// chatWakesSeen is what waited at the last look at the chat. Loop-owned.
	chatWakesSeen map[chatWakeKey]bool

	// episodeNoticeRaised latches each domain.LatchedPerParkedEpisode reason to
	// ONE escalation per parked episode, per agent.
	// duplicatePendingEscalation keys on the pane
	// excerpt, and an agy repaints between every background command, so a
	// parked agy mints a new excerpt on every event and the same proposal is
	// re-raised until the operator's queue is nothing else (finding 5).
	//
	// Keyed per (agent, REASON) — the inner map — and that second level is
	// load-bearing rather than tidy: one parked episode can raise both latched
	// reasons in sequence, since an operator who reads task_source_exhausted and
	// then adds tasks must still get the noop_vs_pending_tasks hand-out proposal.
	// One shared per-agent counter would swallow precisely the row that gets the
	// agent working again.
	//
	// The exhausted notice is the louder half in practice, and the reason it
	// survives the whole spell rather than the queue: under full self-prompting
	// retireNoopEscalation DISMISSES it (its suggestion is the @noop sentinel),
	// so the pending-queue dedup sees nothing and the next sweep raises it again
	// — observed live as a fresh dism:noop audit row roughly every 30 seconds on
	// an agent whose work was simply complete. Nothing on the dismissal path
	// clears this latch, which is what stops that loop at one row.
	//
	// An episode latch rather than a cooldown duration: there is no interval to
	// justify, and the happy path self-clears — confirming the escalation
	// delivers the task, the agent goes working, and the latch is dropped with
	// the episode. Accepted behavior change: after the operator DISMISSES the
	// row, nothing re-raises it until the agent works again.
	//
	// Deliberately not hung on idleSince's idleMark, which would be
	// episode-scoped for free: that mark is written only by the 60s sweep, so
	// an attention-path proposal in the first minute of a park would have
	// nothing to stamp and the next event would re-raise. Cleared wherever
	// idleSince is, and pruned against the live listing in noteIdleAgents.
	//
	// Counts rather than latches so the suppression can name itself exactly
	// ONCE per episode (notePending's rule): 0 = not raised, 1 = raised, n>1 =
	// n-1 repeats ignored. A log line per suppressed event would move the very
	// flood this fixes into the log.
	episodeNoticeRaised map[string]map[domain.EscalateReason]int

	// noticeCooldownUntil bounds a queue notice by WALL CLOCK as well as by
	// episode, per (agent, reason).
	//
	// The episode latch above is not sufficient on its own, and #526 is the
	// report: it is cleared by the working transition (handleTransition's
	// `case "working"` and noteIdleAgents), and an agent waiting on its OWN
	// background shells flips idle->working->idle every time one of them prints
	// a line. Each flip is a fresh episode, so the latch re-arms and the notice
	// is raised again — 454 [no_task_source] rows in one day, four for one agent
	// inside three minutes, every one of them dismissed by hand.
	//
	// A duration is justifiable here where it was not for the latch alone: what
	// is being bounded is not "once per spell" but "how often a queue notice may
	// interrupt a human", and the remedy these notices ask for (register a
	// source, queue work) is one the operator performs on their own clock.
	//
	// Kept ACROSS the parked/working boundary on purpose — that boundary is the
	// bug — and pruned only when the agent leaves the live listing or its pane
	// is recycled, which is a different agent entirely.
	noticeCooldownUntil map[string]map[domain.EscalateReason]time.Time

	// noticeSuppressionNoted is the once-per-(agent, reason) log latch for the
	// two content- and clock-driven suppressions, holding the CAUSE last logged.
	//
	// notePending's rule, for the same reason: an unlogged skip cost a five-round
	// investigation, and a line per suppressed event would put the flood this
	// fixes into the log instead. A CHANGED cause logs again, because "withheld
	// because the agent has shells running" and "withheld because one was raised
	// 3 minutes ago" are different facts about the same agent.
	noticeSuppressionNoted map[string]map[domain.EscalateReason]string

	// backgroundWork holds the last POSITIVE observation, per agent, that the
	// agent is waiting on work IT started (domain.BackgroundWorkRunning).
	//
	// Recorded from the capture that is already in hand, because the sweep that
	// READS it runs on the main loop: autoSendIdleTasks' own doc already names
	// its inline per-row writes as the reason it is no longer "only cheap
	// reads", so a per-row herdr shell-out added there would be strictly worse —
	// and not rare either, since a parked agent in a thirteen-minute build is
	// past reclaimGrace on every one of those thirteen sweeps.
	//
	// A NEGATIVE observation DELETES the entry rather than storing a false: the
	// protection must lapse as soon as the agent's own work is done, and
	// backgroundWorkFresh only ever bounds the case where no capture has been
	// taken at all.
	backgroundWork map[string]backgroundWorkMark

	// refusalEscalated dedupes escalateRefusedAction, holding the last
	// (kind, reason) it raised a row for per agent.
	//
	// Unlike the queue notices above, this path is not sweep-driven: one row per
	// QUEUED ACTION is already a bound, because each action is a separate `hap
	// resolve --send`. But the author on the path this exists for is an LLM, and
	// #526's whole finding is that an LLM asked the same thing on a loop — so an
	// identical refusal, repeated, writes ONE row. A CHANGED refusal is new
	// information and writes again, the same rule noteNoticeWithheld follows.
	//
	// In memory, so a restart re-raises: that fails in the direction of telling
	// the operator too much, which is the safe one here. Pruned with the rest in
	// noteIdleAgents.
	refusalEscalated map[string]string

	// preDeliveryReviewInFlight tracks the one live pre-delivery review per
	// agent; the token lets the outcome handler drop superseded results.
	// Guarded by mu alongside preDeliveryReviewSeq.
	//
	// ONE registry for BOTH review kinds — the outbound action review
	// (llm.enable_rewrite_action) and the task-list review
	// (enable_llm_review_before_auto_send). They are alternatives, never
	// concurrent: act() routes a declared task to the task review and
	// everything else to the action review. Sharing the map is what makes
	// "one pre-delivery review per agent" true across both, and lets
	// cancelPreDeliveryReviewExcept supersede either when a new situation
	// takes the pane. The token is drawn from the shared counter, so each
	// handler's token check also drops the other kind's outcome.
	preDeliveryReviewInFlight map[string]preDeliveryReviewFlight
	preDeliveryReviewSeq      uint64

	// rerankInFlight tracks the one live LLM-as-a-judge re-ranking run per
	// agent; the token lets handleRerankOutcome drop a superseded or cancelled
	// verdict. Guarded by mu alongside rerankSeq. Keyed on the agent, and the
	// entry holds sig.Raw rather than sig.Signature — resolving the signature
	// is what the run is FOR, so there is no learning key yet.
	//
	// rerankCache memoizes verdicts by (raw hash, rendered candidate listing):
	// a parked pane re-captures on every attention event, so without it the
	// judge is paid for repeatedly on one unchanged screen. rerankCacheOrder is
	// its FIFO eviction order.
	//
	// rerankGen is what makes an IN-FLIGHT run answerable to the same
	// invalidation the cache obeys. A reload or a knowledge refresh changes what
	// the judge was asked — its command, prompt and thresholds, or the rules the
	// candidate listing described — so a run started before one and finishing
	// after it answers a question nobody asked any more. The cache is emptied
	// and this counter is bumped together (invalidateRerank); a flight carries
	// the value it started under, and handleRerankOutcome degrades an outcome
	// whose generation has moved to the un-judged cosine answer rather than
	// applying it or repopulating the cache with it.
	rerankInFlight   map[string]rerankFlight
	rerankSeq        uint64
	rerankGen        uint64
	rerankCache      map[string][]domain.RerankResult
	rerankCacheOrder []string
	// rerankKnowledge is the rule-knowledge digest (candidate rows plus learned
	// state) at the last knowledge-driven invalidation ("" = unknown). A fleet
	// pull invalidates only when it moved; see invalidateRerankForKnowledge.
	rerankKnowledge string

	// sweepInFlight dedupes the one live multi-tab form sweep per agent
	// (guarded by mu); outcomes return through sweepResults.
	sweepInFlight map[string]bool
	// lastSweep is the form each agent's tabs were last walked over, and when
	// the walk ended (guarded by mu; sweepEcho).
	lastSweep map[string]sweepMark
	// claudeSettling counts the off-loop Claude menu settles running per agent
	// (guarded by mu; runClaudeSettle). A settling pane is busy to acquirePane
	// and paneBusy, and the unblock self-check waits it out.
	claudeSettling map[string]int

	// sessionRenamePushes counts the `/rename` keystrokes spent per
	// (agent, terminal, name) by the Claude session-name sync, so a pane that
	// never takes the rename is not typed into on every capture forever
	// (guarded by mu). In-memory: a restart forgets the budget, which retries
	// a few times rather than never — the fail-safe direction for a write that
	// changes nothing but a label.
	sessionRenamePushes map[string]int

	// sessionSyncNoted remembers the last reason the session-name sync
	// reported for an agent, so a STANDING condition (an unfoldable session
	// name, a collision that keeps colliding) is logged once rather than on
	// every attention event (guarded by mu).
	sessionSyncNoted map[string]string

	// sessionSyncDeferred remembers the agents whose session-name sync was
	// refused because the agent was not parked, its composer held a draft, or
	// it had only just parked — and the earliest time the sweep may look again
	// (guarded by mu). In-memory like sessionRenamePushes: a restart forgets
	// the backoff, which retries sooner rather than never.
	sessionSyncDeferred map[string]sessionSyncDefer

	// sessionSyncPassRunning latches the one-shot sync pass a false→true flip
	// of [agents] sync_claude_session_name starts, so two flips in quick
	// succession cannot walk the herd twice at once (guarded by mu). Cleared
	// by the pass's own defer, including when it returns early.
	sessionSyncPassRunning bool

	// sessionSyncFlipPending records a false→true flip of
	// [agents] sync_claude_session_name that arrived while sessionSyncPassRunning
	// was held by another pass (guarded by mu). Without it the enable event is
	// dropped and nothing re-runs the one-shot live-herd sync — see
	// releaseSessionSyncPass.
	sessionSyncFlipPending bool

	// rosterPassRunning latches the goroutine a roster publish spawns for its
	// shell-out half (guarded by mu). While a TUI is registered the roster
	// ticks every rosterTickInterval, and one pass can outlive that — a slow
	// workspace listing, a wedged pane get, the cwd budget — so without the
	// latch each tick would stack another pass on top, and every one of them
	// takes a transaction from a pool that hands out two connections. That is
	// the same starvation moving the work off the select loop was meant to fix,
	// arriving through a second door. Released by the goroutine's own defer AND
	// by hand when spawn refuses, or one shutdown race disables the pass for
	// the life of the process.
	rosterPassRunning bool

	// rosterPending is the newest listing waiting to be published (guarded by
	// mu). Latest-wins: a listing arriving while the pass runs replaces this
	// rather than queueing, since an older snapshot can only describe a herd
	// that has moved on.
	rosterPending *rosterSnapshot

	// rosterStoodDown, when set, is called just after the roster worker
	// releases its latch (guarded by mu). Test-only: it is how the handoff
	// window — microseconds wide, and unreachable by timing — is driven
	// deterministically.
	rosterStoodDown func()

	// rosterTickRunning latches the roster TICK's own goroutine (guarded by
	// mu), which lists the herd before publishRoster can hand its shell-out
	// half over. Same single-flight rule, one step earlier in the pass: the
	// listing is a subprocess with a budget in seconds and the tick fires
	// every two, so without it a slow herdr accumulates listings.
	rosterTickRunning bool
	// rosterTickEvery / rosterTickNextAt pace the LOCAL roster tick's backoff
	// and rosterTickDigest is the last listing it compared against; see
	// rosterTickMaxInterval. rosterTickLevel is the demand the previous tick
	// saw, so a TUI that has just opened restarts from the fast tick. All
	// guarded by mu.
	rosterTickEvery  time.Duration
	rosterTickNextAt time.Time
	rosterTickDigest string
	rosterTickLevel  rosterDemandLevel

	// rosterLocationsAt is when the workspace and tab labels were last
	// published (guarded by mu). They cost two herdr subprocesses and name
	// things an operator creates by hand, so they ride their own TTL rather
	// than the tick — which also means most passes have nothing to do at all.
	rosterLocationsAt time.Time

	// rosterRemoteAt is when the roster was last published FOR A REMOTE
	// watcher (guarded by mu); see remoteRosterInterval.
	rosterRemoteAt time.Time
	// rosterWatchersAt / rosterWatched cache the store's RemoteWatchers answer
	// for remoteRosterInterval (see remoteWatched); guarded by mu.
	rosterWatchersAt time.Time
	rosterWatched    bool

	// fleet is the sync loop's state for the health record (own mutex).
	fleet fleetSyncState
	// syncEvents is the send side of Options.SyncEvents when the daemon made
	// the channel itself (FleetSync set, SyncEvents nil).
	syncEvents chan struct{}

	// fleetPushNow carries a control.KindFleetPush nudge to the sync loop,
	// which pushes at once instead of arming the write debounce. Created only
	// when FleetSync is set — under the local engine no loop drains it, and a
	// buffered channel nobody reads would fill on the first nudge and stay
	// full for the life of the process.
	fleetPushNow chan struct{}
	// fleetPullSoon asks the sync loop for a pull now, while a chat connection
	// waits for another machine's answer. nil under the local engine.
	fleetPullSoon chan struct{}
	// chatMesh carries chat to other machines; nil without a chat log.
	chatMesh *chatmesh.Mesh

	// toggleAttempt records, per agent, the signature of the multi-select form
	// this daemon last started answering — the evidence that lets a later
	// delivery accept a tab whose boxes are ALREADY ticked. Without it,
	// "checked ⊆ chosen" is only an inference: an operator halfway through
	// ticking a form, having chosen a subset of what the rule chose, would
	// pass it and have their form completed and submitted for them. With it,
	// hap widens the baseline only where it can point at its own abandoned
	// attempt. Cleared once a delivery completes, so the NEXT form on that
	// agent starts from the strict baseline again. Deliberately in-memory:
	// after a restart hap can no longer prove the ticks are its own, and
	// falling back to "escalate" is the safe direction. Guarded by mu.
	toggleAttempt map[string]string

	// idleSince tracks how long each agent has been continuously parked at a
	// non-busy status, for the auto-send-when-idle poll. Refreshed from the
	// sweep's agent listing: an agent that is still parked on the SAME pane
	// keeps its original timestamp, anything else (busy again, new pane, gone)
	// drops the entry. Deliberately in-memory only — after a daemon restart the
	// clock restarts, which delays an auto-send rather than firing one early.
	// Guarded by mu.
	idleSince map[string]idleMark

	// autoTaskClaim pairs an agent with the specific pending task the idle poll
	// picked for it, so two agents driven in the SAME sweep can never race for
	// the same "[ ]" item — the file itself is not touched until delivery.
	// Cleared when the agent's episode resolves, when it stops being idle, or
	// after autoTaskClaimTTL. Guarded by mu.
	autoTaskClaim map[string]taskClaim

	// pollRedrive backs off re-driving a parked agent whose poll episodes keep
	// resolving to something other than a send.
	//
	// The idle poll deliberately ignores episodeHandled, so it re-drives the same
	// parked pane every sweep. That is what makes a rule graduating (or an
	// operator answering) take effect without waiting for a herdr event — but an
	// episode that escalates leaves the agent parked, its claim dropped and its
	// idle clock untouched, so nothing else stops the poll re-reading that pane
	// once a minute forever, one `ignored` audit row at a time, in a table
	// nothing prunes. Until the escalation gate was removed, that gate stood in
	// for this.
	//
	// Retries still happen, just at a widening interval, so recovery is only
	// delayed and never prevented. Reset the moment the agent stops being parked
	// (noteIdleAgents) — it acted, so whatever was stuck is not stuck any more.
	// In-memory only: a restart grants a fresh budget, which costs one extra
	// pane read.
	pollRedrive map[string]pollRedriveState

	// autoAcceptAttempts counts failed delivery attempts per aged escalation,
	// and autoAcceptAbsent counts consecutive sweeps in which an escalation's
	// agent was missing from the listing. Both are keyed by audit id, guarded
	// by mu, and deliberately NOT persisted: a restart grants a fresh delivery
	// budget (a restart may itself be the fix for a transient adapter fault)
	// and discards half-formed absence observations (an absence must be
	// confirmed by THIS daemon across consecutive ticks). Both fail safe when
	// cleared. Entries are dropped when their escalation reaches a terminal
	// status and opportunistically when an id leaves the eligible set, so they
	// stay bounded by that set rather than by daemon uptime.
	autoAcceptAttempts map[int64]int
	autoAcceptAbsent   map[int64]int
	// autoAcceptPendingLogged remembers the reason each escalation was last
	// left pending for, so notePending can report a NEW reason at INFO without
	// repeating the same one on every sweep. Pruned with the other two.
	autoAcceptPendingLogged map[int64]string
	// autoAcceptNeedsRevert holds the ids whose compensating RevertAutoAccept
	// failed, so a row cannot be stranded in the transient 'auto_accepting'
	// status — invisible to both the operator's queue and the candidate query —
	// until the next daemon restart. Retried on every tick until it sticks.
	autoAcceptNeedsRevert map[int64]bool
	// autoAcceptNeedsFinalize holds deliveries that LANDED but whose finalize
	// did not commit (a transient store failure). Such a row is still
	// 'auto_accepting', a status excluded from BOTH the operator's queue and
	// the candidate query, so without an in-process retry it would stay
	// invisible until the daemon happened to restart. Retried at the top of
	// every sweep and cleared the moment it sticks; empty in a healthy daemon.
	//
	// The VALUE is "was this delivery caused by full self-prompting", carried
	// because the retry has no other way to know: it runs on a later tick with
	// only the id, and MarkAutoAccepted records the attribution alongside the
	// status.
	autoAcceptNeedsFinalize map[int64]bool
	// autoAcceptBaselineWarned latches the once-per-run notice that escalations
	// raised before the signature baseline existed are being skipped.
	autoAcceptBaselineWarned bool
	// fspDegradedLogged latches the once-per-episode notice that
	// full self-prompting mode is configured on but a runtime precondition no longer
	// holds. Reset on config reload and whenever the preconditions pass
	// again, so each degradation episode logs exactly once.
	fspDegradedLogged bool
	// fspCeilingLatched stops full self-prompting the instant a [limits] ceiling
	// is reached, without waiting for the config write to land and the reload to
	// come back — the sweep that noticed must not deliver anything else.
	//
	// It also de-duplicates: one ceiling produces one config write and one
	// operator notification, not one per candidate row.
	//
	// Cleared on config reload, which is what lets the operator switch the mode
	// back on after checking in. That is safe because the ceiling itself is
	// still there — the rate row is unchanged, so the very next candidate
	// re-trips it unless the counters were reset by real human interaction.
	fspCeilingLatched bool

	// snapshotSaved caches which signatures already have a provenance
	// snapshot this daemon lifetime (guarded by mu), so the hot path skips
	// the no-op INSERT OR IGNORE write transaction on repeat sightings.
	snapshotSaved map[string]bool

	// wsNames caches the workspace id→name listing for task-source
	// workspace matching; refreshed after workspaceCacheTTL.
	wsNames   map[string]string
	wsNamesAt time.Time

	// paneCwds caches per-pane working directory for the {cwd} placeholder in
	// next_task_template; declaredTask runs on the main loop and must not shell
	// out to `pane get` on every event. Entries expire after workspaceCacheTTL
	// and are refreshed OFF the main loop. paneCwdRefreshing dedupes concurrent
	// background refreshes per pane.
	paneCwds          map[string]paneCwdEntry
	paneCwdRefreshing map[string]bool

	// agyOutsideWorkspace records agy agents seen asking permission for files
	// outside the directory they were started in, keyed by agent id. In
	// memory only: it is an advisory about how an agent was launched, so
	// losing it on restart costs one re-observation and nothing else.
	agyOutsideWorkspace map[string]agyWorkspaceNote

	// Background lifecycle. bg tracks every goroutine and AfterFunc callback
	// the daemon spawns via spawn/afterFunc; Run awaits it (shutdownBackground)
	// before its deferred matcher/embedder Close — and before the caller closes
	// the Store — so no background work can touch a store or matcher after it is
	// closed (the source of the "database is closed" warnings and capture
	// flakiness). lifeMu guards closing + timers. closing latches at shutdown so
	// no new background work is scheduled. timers holds pending (unfired)
	// AfterFunc timers so shutdown can Stop them. shutdownCtx is cancelled at
	// shutdown for background work that must outlive a single pipeline ctx yet
	// still stop on daemon teardown (verify-unblock and semantic-init, which
	// previously rooted at context.Background() and so ignored shutdown).
	lifeMu         sync.Mutex
	closing        bool
	timers         map[*time.Timer]struct{}
	bg             sync.WaitGroup
	shutdownCtx    context.Context
	cancelShutdown context.CancelFunc

	// lastRetentionSweep throttles the audit-excerpt sweep to once a day off
	// the 1-minute ticker. In memory on purpose: a restart re-running it is
	// harmless (the sweep skips rows already blanked), and persisting it would
	// buy nothing. Guarded by d.mu.
	lastRetentionSweep time.Time

	// lastStreamPrune throttles the orchestrator event log's own retention to
	// once a day, independently of the [logging] windows. Guarded by d.mu.
	lastStreamPrune time.Time
	// stream is the orchestrator event log's writer queue and announcement
	// pass, both off the loop (see streamState).
	stream streamState
	// lastAutoAccept is what the most recent auto-accept pass looked at, read
	// by the announcement right after it. Loop-owned.
	lastAutoAccept autoAcceptPassReport

	// orch is the full-self-prompting orchestrator session (orchestrator.go).
	orch orchestratorState

	// lastNodeUpsert throttles the nodes-row write to domain.NodeHeartbeat off
	// the faster health-file beat. Zero means "never written", so a starting
	// daemon appears in the fleet on its first beat rather than a minute later.
	// Guarded by d.mu.
	lastNodeUpsert time.Time
	lastNodeSaid   nodeSwitches // as last written there
}

// idleMark is one agent's parked-since timestamp, pinned to the terminal it
// was observed on. Herdr REUSES pane ids and reports the recreated terminal
// behind one via a new terminal_id — the same signal SyncAgentTerminalID
// treats as a lifecycle reset. Both are compared, so a fresh agent landing on
// a recycled pane starts its own idle clock instead of inheriting the previous
// occupant's age and being handed work before a full minute of idle.
// terminalID is empty on older herdr and on event-socket transitions, where
// the pane id alone remains the best available identity.
type idleMark struct {
	paneID     string
	terminalID string
	at         time.Time
}

// taskClaim is the pending task the idle poll assigned to one agent, plus the
// source it came from and when the claim was made (for the TTL sweep).
type taskClaim struct {
	sourcePath string
	taskText   string
	at         time.Time
}

// paneCwdEntry is one cached pane working directory with its capture time.
type paneCwdEntry struct {
	cwd string
	at  time.Time
}

type llmOutcome struct {
	situation domain.Situation
	sig       domain.SignatureResult
	request   domain.LLMRequest
	decision  *domain.LLMDecision
	err       error
}

// preDeliveryReviewFlight is the registry entry for one in-flight outbound action
// review. requestID names the staged llm_requests row so a cancelled flight
// can expire it (a lingering pending row would block other consults for this
// agent until expireStaleLLMWork reclaims it).
type preDeliveryReviewFlight struct {
	signature string
	requestID string
	token     uint64
	cancel    context.CancelFunc
}

// actionReviewOutcome carries a finished action review back into the main
// loop. The fallback template is snapshotted at handoff so a config reload
// mid-flight cannot change the failure behavior of an already-launched
// review.
type actionReviewOutcome struct {
	situation domain.Situation
	sig       domain.SignatureResult
	tr        domain.AgentTransition
	dec       domain.Decision
	learned   string // original learned form for RecordDecision
	fallback  string // snapshotted rewrite_action_fallback_template
	agentName string // agent short name, for {agent_name}
	request   domain.LLMRequest
	decision  *domain.LLMDecision
	err       error
	token     uint64
}

// taskGenOutcome carries a finished idle task generation back into the main
// loop: the suggested task text, or an error the daemon surfaces as a
// retryable escalation. The request rides along so the pending guard can be
// cleared exactly like a consult.
type taskGenOutcome struct {
	situation domain.Situation
	sig       domain.SignatureResult
	tr        domain.AgentTransition
	request   domain.LLMRequest
	task      string
	err       error
	// reason is the escalate reason that triggered this generation —
	// ReasonNoTaskSource (no source at all) or ReasonTaskSourceExhausted (a
	// declared source matched but ran out) — carried through so the eventual
	// success escalation is tagged with the reason that actually applies.
	reason domain.EscalateReason
}

// sweepOutcome carries a finished multi-tab form sweep back into the main
// loop: the situation with content/options aggregated across all tabs, or —
// degraded — the original single-frame situation plus the failure reason
// (a degraded capture escalates; it must never feed an LLM consult).
type sweepOutcome struct {
	situation domain.Situation
	tr        domain.AgentTransition
	agentName string
	degraded  bool
	reason    string
}

// New creates a daemon.
func New(opt Options) (*Daemon, error) {
	if opt.Clock == nil {
		opt.Clock = ports.SystemClock{}
	}
	if opt.TaskStoreFactory == nil {
		// The store is the database provider's backend, so the default registry
		// carries it when the store can keep lists; a store that cannot leaves
		// the provider refused at use time rather than served from a file.
		var lists []taskstore.Option
		if tl, ok := opt.Store.(ports.TaskListStore); ok {
			lists = append(lists, taskstore.WithTaskLists(tl))
		}
		opt.TaskStoreFactory = func(cfg config.Config) *taskstore.Registry {
			return taskstore.NewRegistry(cfg, lists...)
		}
	}
	// The two seams below are kept as func fields because tests inject them.
	// Their production implementations close over `d`, so they are assigned
	// after the Daemon exists (see the wiring just below its construction).
	if opt.PaneReadLines <= 0 {
		opt.PaneReadLines = 50
	}
	if opt.ResolveSelf == nil {
		opt.ResolveSelf = selfpath.Resolve
	}
	var syncEvents chan struct{}
	if opt.FleetSync != nil && opt.SyncEvents == nil {
		syncEvents = make(chan struct{}, 1)
		opt.SyncEvents = syncEvents
	}
	var fleetPushNow, fleetPullSoon chan struct{}
	if opt.FleetSync != nil {
		fleetPushNow = make(chan struct{}, 1)
		fleetPullSoon = make(chan struct{}, 1)
	}
	d := &Daemon{
		syncEvents:                syncEvents,
		fleetPushNow:              fleetPushNow,
		fleetPullSoon:             fleetPullSoon,
		opt:                       opt,
		taskSnapshots:             map[string]taskSnapshot{},
		taskReclaimResults:        make(chan taskReclaimOutcome, 32),
		verifyUnblockDelay:        unblockCheckDelay,
		agyHandoutSettle:          agyHandoutSettleDelay,
		transitions:               make(chan domain.AgentTransition, 256),
		nudges:                    make(chan control.Kind, 16),
		started:                   make(chan struct{}),
		llmResults:                make(chan llmOutcome, 16),
		actionReviewResults:       make(chan actionReviewOutcome, 16),
		rerankResults:             make(chan rerankOutcome, 16),
		taskListReviewResults:     make(chan taskListReviewOutcome, 16),
		taskGenResults:            make(chan taskGenOutcome, 16),
		sweepResults:              make(chan sweepOutcome, 16),
		learnResults:              make(chan learnOutcome, 16),
		delayedTr:                 make(chan domain.AgentTransition, 256),
		pendingCapture:            map[string]*captureEntry{},
		captureStarted:            map[string]bool{},
		episodeHandled:            map[string]bool{},
		followUpRecaptures:        map[string]int{},
		captureGen:                map[string]uint64{},
		learnInFlight:             map[string]bool{},
		lastAutoSend:              map[string]time.Time{},
		lastAutoNoop:              map[string]time.Time{},
		episodeNoticeRaised:       map[string]map[domain.EscalateReason]int{},
		noticeCooldownUntil:       map[string]map[domain.EscalateReason]time.Time{},
		backgroundWork:            map[string]backgroundWorkMark{},
		noticeSuppressionNoted:    map[string]map[domain.EscalateReason]string{},
		refusalEscalated:          map[string]string{},
		preDeliveryReviewInFlight: map[string]preDeliveryReviewFlight{},
		rerankInFlight:            map[string]rerankFlight{},
		rerankCache:               map[string][]domain.RerankResult{},
		sweepInFlight:             map[string]bool{},
		lastSweep:                 map[string]sweepMark{},
		claudeSettling:            map[string]int{},
		sessionRenamePushes:       map[string]int{},
		sessionSyncNoted:          map[string]string{},
		sessionSyncDeferred:       map[string]sessionSyncDefer{},
		toggleAttempt:             map[string]string{},
		idleSince:                 map[string]idleMark{},
		autoTaskClaim:             map[string]taskClaim{},
		pollRedrive:               map[string]pollRedriveState{},
		autoAcceptAttempts:        map[int64]int{},
		autoAcceptAbsent:          map[int64]int{},
		autoAcceptPendingLogged:   map[int64]string{},
		autoAcceptNeedsRevert:     map[int64]bool{},
		autoAcceptNeedsFinalize:   map[int64]bool{},
		snapshotSaved:             map[string]bool{},
		paneCwds:                  map[string]paneCwdEntry{},
		paneCwdRefreshing:         map[string]bool{},
		agyOutsideWorkspace:       map[string]agyWorkspaceNote{},
		embedder:                  opt.Embedder,
		timers:                    map[*time.Timer]struct{}{},
	}
	// The shutdown context must exist before reload(): reload spawns the
	// semantic-init goroutine, which roots at shutdownCtx so daemon teardown
	// stops it. It is a child of Background (not a Run ctx, which does not yet
	// exist) and is cancelled by shutdownBackground.
	d.shutdownCtx, d.cancelShutdown = context.WithCancel(context.Background())
	if opt.MatchIndexDir != "" {
		d.matcher = match.New(opt.MatchIndexDir)
	}
	// Assigned here rather than above because the production implementations
	// need the Daemon: they dispatch on the locator through the registry that
	// reload() installs, so a provider change takes effect without a restart.
	// Both remain injectable — a test that set them keeps its own.
	if d.opt.ReadTaskFile == nil {
		d.opt.ReadTaskFile = d.readTaskList
	}
	if d.opt.MutateTaskFile == nil {
		d.opt.MutateTaskFile = d.mutateTaskList
	}
	if err := d.reload(); err != nil {
		d.cancelShutdown()
		return nil, err
	}
	return d, nil
}

// taskStore resolves the backend serving a locator, dispatching on the
// locator's SCHEME rather than on any source's configured provider — see
// Registry.ForLocator for why a ledger row written under an older provider must
// still reach the backend that owns it.
func (d *Daemon) taskStore(locator string) (ports.TaskStore, error) {
	d.mu.Lock()
	stores, override := d.stores, d.testTaskStore
	d.mu.Unlock()
	if override != nil {
		return override(locator)
	}
	if stores == nil {
		return nil, fmt.Errorf("task store registry is not configured")
	}
	return stores.ForLocator(locator)
}

// taskStoreTimeout is the per-call backend deadline from current config.
func (d *Daemon) taskStoreTimeout() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.TaskSourceProvider.TaskStoreTimeout()
}

// taskCallCtx bounds one backend READ. A local call has no deadline worth
// wiring; a remote one is additionally bounded by the HTTP client's own
// timeout, so this is a backstop rather than the only guard.
func (d *Daemon) taskCallCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(d.shutdownCtx, d.taskStoreTimeout())
}

// taskMutateCtx bounds one whole read-modify-write, which is a different budget
// from a read and must not be confused with one.
//
// It has to cover THREE things, not one: the wait for another process's
// advisory lock (which taskfile's flock loop takes without any context
// awareness), then the store's read, then its write. Budgeting a single
// timeout for all of it is self-defeating — under exactly the contention the
// widened lock wait exists for, the lock would be acquired near the deadline
// and the read would then fail instantly with "context deadline exceeded",
// making the mutation guaranteed to fail precisely when it mattered.
func (d *Daemon) taskMutateCtx(lockWait time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(d.shutdownCtx, lockWait+2*d.taskStoreTimeout())
}

// readTaskList is the production ReadTaskFile.
//
// A REMOTE list is served from the snapshot cache and refreshed off the loop; a
// local one reads through, byte for byte as before. Gating on the store's own
// declaration rather than on config is what keeps the default provider — and
// its entire test suite — untouched.
func (d *Daemon) readTaskList(locator string) ([]byte, error) {
	store, err := d.taskStore(locator)
	if err != nil {
		return nil, err
	}
	if ports.TaskStoreRemote(store) {
		return d.cachedTaskList(locator)
	}
	ctx, cancel := d.taskCallCtx()
	defer cancel()
	return store.Read(ctx, locator)
}

// mutateTaskList is the production MutateTaskFile.
//
// The lock wait widens for a REMOTE store. taskLockWait is 2s because this ran
// on the main select loop over a local file; a sibling hap process holding the
// lock across a gist read-modify-write holds it for two round trips, so keeping
// 2s there would routinely lose the lock and skip a legitimate hand-out — a
// silent throughput loss that looks like nothing happening.
func (d *Daemon) mutateTaskList(locator string, fn func(string) (string, error)) error {
	store, err := d.taskStore(locator)
	if err != nil {
		return err
	}
	wait := taskLockWait
	if ports.TaskStoreRemote(store) {
		if remote := 2 * d.taskStoreTimeout(); remote > wait {
			wait = remote
		}
	}
	ctx, cancel := d.taskMutateCtx(wait)
	defer cancel()
	// Capture what the mutator produced so the snapshot can be replaced with
	// it: Mutate read that content inside the lock, so there is no staleness
	// after a write and no second round trip.
	var written []byte
	var before string
	_, err = store.Mutate(ctx, locator, wait, func(content string) (string, error) {
		out, mErr := fn(content)
		if mErr == nil {
			before, written = content, []byte(out)
		}
		return out, mErr
	})
	if ports.TaskStoreRemote(store) {
		d.noteTaskListWritten(locator, written, err)
	}
	if err == nil {
		d.emitChecklistDiff(ctx, locator, before, string(written))
	}
	return err
}

// spawn runs fn on a tracked background goroutine so shutdownBackground can
// await it, reporting whether it actually SCHEDULED fn. A spawn after shutdown
// has begun is dropped (fn never runs): the daemon is tearing down and nothing
// new may touch the store/matcher. Callers that reserve d.mu-guarded state
// before spawning and release it in fn's defer (sweepInFlight,
// paneCwdRefreshing) must tolerate that release being skipped on a dropped
// spawn — harmless there, since it only happens once closing has latched and no
// further deliveries run. Callers that must not report success on a drop (a
// learn retry, which would otherwise consume the operator's queued request)
// check the return value.
func (d *Daemon) spawn(fn func()) bool {
	d.lifeMu.Lock()
	if d.closing {
		d.lifeMu.Unlock()
		return false
	}
	d.bg.Add(1)
	d.lifeMu.Unlock()
	go func() {
		defer d.bg.Done()
		fn()
	}()
	return true
}

// afterFunc schedules fn after delay on a tracked timer so shutdownBackground
// can Stop still-pending ones and await any already-firing callback. It returns
// the timer for callers that supersede it (stopTimer), or nil if the daemon is
// already shutting down (fn is never scheduled). The callback removes itself
// from the registry before running so a concurrent stopTimer/shutdown does not
// double-count its WaitGroup slot.
func (d *Daemon) afterFunc(delay time.Duration, fn func()) *time.Timer {
	d.lifeMu.Lock()
	if d.closing {
		d.lifeMu.Unlock()
		return nil
	}
	d.bg.Add(1)
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		d.lifeMu.Lock()
		delete(d.timers, t)
		d.lifeMu.Unlock()
		defer d.bg.Done()
		fn()
	})
	d.timers[t] = struct{}{}
	d.lifeMu.Unlock()
	return t
}

// stopTimer cancels a tracked timer scheduled by afterFunc (used to supersede a
// pending capture, and by shutdownBackground to drain unfired timers). If Stop
// wins the race — the callback had not started — it releases that timer's
// WaitGroup slot, since the callback will never run to release it itself. A
// callback already past its own registry-delete releases its own slot.
func (d *Daemon) stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	d.lifeMu.Lock()
	_, tracked := d.timers[t]
	if tracked {
		delete(d.timers, t)
	}
	d.lifeMu.Unlock()
	if tracked && t.Stop() {
		d.bg.Done()
	}
}

// shutdownBackground latches closing, cancels shutdownCtx, drains pending
// timers, and awaits every tracked goroutine/callback. Run calls it before its
// deferred matcher/embedder Close (and hence before the caller's Store.Close),
// so teardown never races live background work against a closed store or index.
func (d *Daemon) shutdownBackground() {
	d.lifeMu.Lock()
	d.closing = true
	pending := make([]*time.Timer, 0, len(d.timers))
	for t := range d.timers {
		pending = append(pending, t)
	}
	d.lifeMu.Unlock()

	d.cancelShutdown() // stop shutdownCtx-rooted work (verify-unblock, semantic-init)
	for _, t := range pending {
		d.stopTimer(t)
	}
	d.bg.Wait()
}

// reload re-reads TOML config and rebuilds derived state (classifier,
// never-auto list). Malformed config keeps the previous good state.
func (d *Daemon) reload() error { return d.reloadWith(false) }

// reloadWith(forceEmbedder=true) additionally rebuilds the embedder from a
// FRESH instance even when the [embedding] config is unchanged — a new
// instance starts with a clean degraded-failure latch, so a re-embed
// request can retry a model that previously failed. (With a static
// Options.Embedder — tests — there is nothing to swap; the pass still
// re-runs initSemantic.)
func (d *Daemon) reloadWith(forceEmbedder bool) error {
	cfg, err := config.Load(d.opt.ConfigPath)
	if err != nil {
		slog.Error("config reload failed; keeping previous config", "error", err)
		return err
	}
	// A reload also follows signature deletion: drop the snapshot cache so
	// a re-learned rule re-captures its situation.
	d.mu.Lock()
	if d.snapshotSaved != nil {
		d.snapshotSaved = map[string]bool{}
	}
	d.mu.Unlock()
	// Every re-ranking verdict — cached, or still being computed — answers a
	// question posed under the OLD config: the judge's own prompt, its relevance
	// threshold, how many candidates it saw. A reload also follows signature
	// deletion and learned-data resets. Invalidated unconditionally rather than
	// on a section comparison: turning the judge off and on again must not
	// resurrect the answers it gave before.
	d.invalidateRerank()
	allow, errs := domain.NewNeverAutoList(!cfg.Safety.DisableNeverAutoSeedPatterns,
		cfg.Safety.DisabledSeedPatterns, cfg.Safety.NeverAutoPatterns, neverAutoRules(cfg.Safety))
	for _, e := range errs {
		slog.Warn("never-auto pattern rejected", "error", e)
	}
	actions, actionErrs := domain.NewNeverAutoActionList(cfg.Safety.EnableNeverAutoActionSeeds,
		cfg.Safety.DisabledSeedPatterns, neverAutoActionRules(cfg.Safety))
	for _, e := range actionErrs {
		slog.Warn("never-auto action pattern rejected", "error", e)
	}
	cls := classify.New(cfg.Classifier)

	llmPort := d.opt.LLM
	if d.opt.LLMFactory != nil {
		llmPort = d.opt.LLMFactory(cfg)
	}
	// Built BEFORE the lock and swapped inside it: registry construction does
	// no I/O and cannot fail, so there is never a half-built one to reason
	// about, and a reload that gets this far always has a usable store.
	stores := d.opt.TaskStoreFactory(cfg)

	d.mu.Lock()
	prev, first := d.cfg, !d.configured
	d.configured = true
	d.cfg = cfg
	d.neverAuto = allow
	d.neverAutoActions = actions
	d.classifier = cls
	d.llm = llmPort
	d.stores = stores
	// A provider or credential change can point the same locator at different
	// content, so nothing cached under the old registry may outlive it.
	d.taskSnapshots = map[string]taskSnapshot{}
	// A reload starts a fresh full self-prompting degradation episode: the config (or
	// the world it described) changed, so the next blocked sweep re-explains.
	d.fspDegradedLogged = false
	// Likewise the ceiling stand-down: a reload is how the operator's re-enable
	// reaches this daemon, and a latch that outlived it would silently ignore
	// them. The rate row is untouched, so a ceiling that still stands re-trips
	// on the very next candidate.
	d.fspCeilingLatched = false
	d.mu.Unlock()

	// How text reaches a claude composer lives in the herdr ADAPTER (only it
	// knows paste from keystrokes), so the key is pushed there rather than read
	// at each send site — every send path, present and future, gets it through
	// ports.SendToAgent. Applied on the first load too: the daemon is the one
	// process that sends, so this is the only place it needs to happen.
	if s, ok := d.opt.Herdr.(ports.ClaudeTypedInputSetter); ok {
		s.SetClaudeTypedInput(cfg.Agents.ClaudeTypedInput)
	}
	if !first && prev.Agents.ClaudeTypedInput != cfg.Agents.ClaudeTypedInput {
		slog.Info("claude typed input changed", "claude_typed_input", cfg.Agents.ClaudeTypedInput)
	}

	// A false→true flip of the session-name sync has nothing to act on until
	// some agent's next attention event, which for a parked herd can be hours
	// away: the sync is a side effect of a CAPTURE, and neither this reload nor
	// the reconcile that follows it schedules one (reconcileAttentionWith skips
	// every episode it has already handled). So the flip drives its own one-shot
	// pass over the live agents — see syncClaudeSessionNamesNow.
	//
	// `!first` on purpose. The New() path calls reload() before Run exists, and
	// a pass started there would race the startup sweep's own reconcile with no
	// loop behind it. Almost nothing is lost: the startup reconcile re-drives
	// every PARKED agent (episodeHandled is empty at that point), which is the
	// set a rename can be pushed to — Path 2 requires idle/done. A working agent
	// adopts its name the moment it parks.
	//
	// The one gap this leaves is deliberate rather than covered:
	// reconcileAttentionWith marks a pane handled and THEN skips it when
	// hasOpenEscalation says a row is still open, so an agent carrying an
	// escalation across the restart is never re-driven for the life of the
	// process. An escalation is a durable DB row and does not imply a modal is
	// standing, so such an agent can sit at an ordinary empty composer unsynced
	// until it next goes working→parked. A daemon STARTED with the key on
	// therefore still has the pre-fix behaviour for exactly those agents; the
	// flip path covers them because it does not consult episodeHandled at all.
	if !first && !prev.Agents.SyncClaudeSessionName && cfg.Agents.SyncClaudeSessionName {
		d.startClaudeSessionNameSync()
	}
	// Turning the orchestrator on (the key, or the mode it rides on) starts it
	// — or wakes a session left dormant — now rather than at the next sweep,
	// and turning it off sends the dormant message now. `!first` for the reason
	// above: Run drives its own startup pass. Called after the unlock — the
	// pass takes d.mu itself.
	if !first && d.orchestratorModeOn(prev) != d.orchestratorModeOn(cfg) {
		d.startOrchestratorPass(nil)
	}

	d.reloadEmbedder(prev, cfg, first || forceEmbedder)
	slog.Info("configuration loaded", "path", d.opt.ConfigPath)
	return nil
}

// readVisible returns the pane's current on-screen content when the adapter
// supports it (needed to see a standing menu, which the consuming "recent"
// read can miss), falling back to ReadPane otherwise.
func (d *Daemon) readVisible(ctx context.Context, paneID string, lines int) (string, error) {
	if vr, ok := d.opt.Herdr.(ports.VisiblePaneReader); ok {
		return vr.ReadPaneVisible(ctx, paneID, lines)
	}
	return d.opt.Herdr.ReadPane(ctx, paneID, lines)
}

// llmPort returns the current LLM port (rebuilt on reload when a factory is
// configured).
func (d *Daemon) llmPort() ports.LLMPort {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.llm
}

func (d *Daemon) snapshot() (config.Config, *domain.NeverAutoList, *classify.Classifier) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg, d.neverAuto, d.classifier
}

// actionRefused reports why the action hap is about to send is refused by the
// ACTION rules, or "" when nothing matched.
//
// It is deliberately a separate accessor rather than a fourth return from
// snapshot: every existing caller screens SITUATION text and must not acquire
// an action screen by accident. The call sites that do want it are the ones
// that hold a chosen answer — act, the action review, and the LLM promotion —
// plus the orchestrator's actionScreen, whose "operator" is itself an LLM.
//
// Deliberately NOT applied where the outbound text is a generated TASK PROMPT
// (tasklistreview, generatedTaskUnsafe): these rules describe menu options one
// must never pick, and matching them against prose an agent is being asked to
// do would refuse work for containing a phrase. Nor to an operator's own reply
// in deliverreply — a human choosing to widen a permission is the human's call,
// which is the same reasoning that leaves the operator path unscreened.
func (d *Daemon) actionRefused(agentType, action string) string {
	d.mu.RLock()
	actions := d.neverAutoActions
	d.mu.RUnlock()
	if hit, matched := actions.Match(agentType, action); matched {
		return hit.Diagnostic()
	}
	return ""
}

// embedderState reports the current semantic-matching health for the heartbeat
// record. A hard native abort never reaches here (it kills the process first);
// this only distinguishes disabled / starting / soft-degraded / ready.
func (d *Daemon) embedderState() daemonhealth.EmbedderState {
	state, _ := d.embedderHealth()
	return state
}

// embedderHealth reports the semantic-matching state plus, when the engine
// offers it, the diagnostics explaining a degrade (timeout counts, effective
// budgets, last error). Diagnostics() is an optional accessor, type-asserted
// like Degraded() so alternate embedders and fakes keep compiling.
func (d *Daemon) embedderHealth() (daemonhealth.EmbedderState, *daemonhealth.EmbedderDiag) {
	d.mu.RLock()
	disabled := d.cfg.Embedding.Disabled
	d.mu.RUnlock()
	if disabled {
		return daemonhealth.EmbedderDisabled, nil
	}
	var diag *daemonhealth.EmbedderDiag
	degraded := false
	if emb := d.embedderPort(); emb != nil {
		if dg, ok := emb.(interface{ Diagnostics() embedder.Diagnostics }); ok {
			s := dg.Diagnostics()
			degraded = s.Degraded
			diag = &daemonhealth.EmbedderDiag{
				ConsecutiveFailures: s.ConsecutiveFailures,
				MaxFailures:         s.MaxFailures,
				Timeouts:            s.Timeouts,
				Failures:            s.Failures,
				LastError:           s.LastError,
				EmbedTimeoutMs:      int(s.EmbedTimeout / time.Millisecond),
				WarmTimeoutMs:       int(s.WarmTimeout / time.Millisecond),
				TimeoutBound:        s.TimeoutBound(),
			}
		} else if dg, ok := emb.(interface{ Degraded() bool }); ok {
			degraded = dg.Degraded()
		}
	}
	if degraded {
		return daemonhealth.EmbedderDegraded, diag
	}
	// Keep the diagnostics on a healthy embedder too: a run of timeouts that
	// has not yet latched is exactly the early warning an operator wants.
	if d.semanticReady.Load() {
		return daemonhealth.EmbedderReady, diag
	}
	return daemonhealth.EmbedderStarting, diag
}

// writeHealth refreshes the heartbeat file (best-effort; a failed write is
// logged once at debug and never disturbs the loop). No-op without a StateDir.
func (d *Daemon) writeHealth(startedAt time.Time) {
	if d.opt.StateDir == "" {
		return
	}
	state, diag := d.embedderHealth()
	h := daemonhealth.Health{
		PID:            os.Getpid(),
		Version:        buildinfo.Version,
		StartedAt:      startedAt,
		HeartbeatAt:    d.opt.Clock.Now(),
		Embedder:       state,
		EmbedderDiag:   diag,
		ExePath:        d.exePath,
		BinaryReplaced: d.binaryReplaced.Load(),
		FleetSync:      d.fleetHealth(),
		Chat:           d.chatHealth(),
		Orchestrator:   d.orchestratorHealth(),
		AgyWorkspace:   d.agyWorkspaceHealth(),
	}
	if err := daemonhealth.Write(d.opt.StateDir, h); err != nil {
		slog.Debug("heartbeat write failed", "error", err)
	}
}

// maybeUpsertNode refreshes this node's row at most once per
// domain.NodeHeartbeat, and is called from the faster health-file beat.
//
// The two cadences are separate because they answer different questions. The
// health FILE says whether this daemon is hung and has to be current to the
// second; the nodes ROW says whether this machine is still out there, which no
// reader asks with more precision than domain.NodeStale. Sharing one cadence
// meant a database row every ten seconds — ungated, always a real change since
// last_seen differs every time, and on the shared engine one sync push each
// (the push debounce is shorter than the beat, so nothing coalesced).
//
// The first call always writes: a daemon that has just started must appear to
// the fleet immediately, not after a full interval.
func (d *Daemon) maybeUpsertNode(startedAt time.Time, now time.Time) {
	cfg, _, _ := d.snapshot()
	// A change of these is published at once. Chat: the others connect, or stop
	// queueing messages, on the strength of it. The orchestrator: their TUI
	// finds its row by the pane, and says there whether it is watching.
	said := d.nodeSwitches(cfg)
	d.mu.Lock()
	if !d.lastNodeUpsert.IsZero() && now.Sub(d.lastNodeUpsert) < domain.NodeHeartbeat && said == d.lastNodeSaid {
		d.mu.Unlock()
		return
	}
	d.lastNodeUpsert, d.lastNodeSaid = now, said
	d.mu.Unlock()
	d.upsertNode(startedAt)
}

// nodeSwitches is what the nodes row says about this machine's settings.
type nodeSwitches struct {
	chat             bool
	orchestrator     domain.OrchestratorMode
	orchestratorPane string
}

func (d *Daemon) nodeSwitches(cfg config.Config) nodeSwitches {
	return nodeSwitches{
		chat:             cfg.Chat.Enabled,
		orchestrator:     domain.OrchestratorModeOf(d.orchestratorModeOn(cfg)),
		orchestratorPane: d.orchestratorIdentity().PaneID,
	}
}

// upsertNode refreshes this node's row in the shared nodes table: label,
// version, start time, last seen. It is how other machines learn this one
// exists and whether its daemon is still reporting.
func (d *Daemon) upsertNode(startedAt time.Time) {
	label := d.opt.NodeLabel
	if label == "" {
		if h, err := os.Hostname(); err == nil {
			label = h
		}
	}
	cfg, _, _ := d.snapshot()
	said := d.nodeSwitches(cfg)
	err := d.opt.Store.UpsertNode(context.Background(), domain.NodeInfo{
		Label:            label,
		HapVersion:       buildinfo.Version,
		StartedAt:        startedAt,
		LastSeen:         d.opt.Clock.Now(),
		ChatEnabled:      said.chat,
		Orchestrator:     said.orchestrator,
		OrchestratorPane: said.orchestratorPane,
	})
	if err != nil {
		slog.Debug("node heartbeat write failed", "error", err)
	}
}

// checkOwnBinary detects that this daemon's own executable was REMOVED —
// what a plugin upgrade ends in, since herdr installs each release into its
// own directory and removes the previous one: at once before herdr 0.9.5, and
// only after the herdr server using it has exited from 0.9.5 on. So on a
// current herdr this is the backstop, not the upgrade path — a superseded
// daemon whose files are still there is replaced by install.sh's handover or
// by the next event hook's `daemon --ensure`, and this fires when herdr's
// cleanup finally deletes them. The process survives that, but every
// child it spawns by path does not: the LLM CLI can no longer launch `hap mcp`
// (so consults come back with no decision at all) and the embed worker fails
// until the degrade latch trips. Nothing else notices — the version in the lock
// file still matches, because it is OUR version.
//
// It returns true when the caller should stop the loop: a live successor was
// found and started, and this daemon's job is to get out of its way. With no
// successor to hand to it keeps running and flags health instead — a daemon
// that can no longer spawn children still beats no daemon at all, and the
// operator's remedy (`hap daemon --ensure` from a good binary) is the same.
func (d *Daemon) checkOwnBinary() bool {
	if d.exePath == "" || d.handedOff.Load() {
		return false
	}
	if !selfpath.Missing(d.exePath) {
		return false
	}
	// Flag health BEFORE requiring a HandOff hook: noticing costs one Stat,
	// and an operator reading `hap status` deserves the answer whether or not
	// this build can do anything about it.
	successor, err := d.opt.ResolveSelf()
	if err != nil || successor == "" || selfpath.Same(successor, d.exePath) {
		if d.binaryReplaced.CompareAndSwap(false, true) {
			slog.Error("this daemon's binary was removed and no replacement could be found; "+
				"child processes (LLM MCP server, embed worker) will fail until a new daemon takes over",
				"exe_path", d.exePath, "error", err)
		}
		return false
	}
	if d.opt.HandOff == nil {
		if d.binaryReplaced.CompareAndSwap(false, true) {
			slog.Error("this daemon's binary was removed and it cannot start a replacement itself",
				"exe_path", d.exePath, "successor", successor)
		}
		return false
	}
	// A failed handoff must be RETRYABLE — the successor may simply not be
	// fully installed yet, or the fork may have hit a transient limit — but
	// not retried every 10s heartbeat, which would spawn-storm. One attempt
	// per interval, and the latch is only taken on success (below), where it
	// guarantees the spawn already in flight is not raced by a second one.
	now := d.opt.Clock.Now()
	if last := d.lastHandoff.Load(); last != 0 && now.Sub(time.Unix(0, last)) < handoffRetryInterval {
		return false
	}
	d.lastHandoff.Store(now.UnixNano())

	slog.Warn("hap was upgraded underneath this daemon; handing the herd over to the new binary",
		"old", d.exePath, "new", successor)
	if err := d.opt.HandOff(successor); err != nil {
		// The successor never started, so stopping would leave nothing
		// monitoring. Stay up, degraded, and retry on a later heartbeat.
		d.binaryReplaced.Store(true)
		slog.Error("could not start the replacement daemon; staying up with a removed binary",
			"new", successor, "error", err, "retry_in", handoffRetryInterval)
		return false
	}
	// Latch only now: from here the successor is starting and a second spawn
	// would race it for the daemon lock.
	d.handedOff.Store(true)
	return true
}

// Run drives the daemon until ctx is done. It never panics: every handler
// runs under the fail-safe guard (NFR-004).
func (d *Daemon) Run(ctx context.Context) error {
	// Everything Run starts roots at a context IT controls. Run can now
	// return without the caller's ctx being cancelled (the upgrade handoff
	// below), and the background goroutines — the event subscriber above all,
	// which loops on reconnect backoff — would then never unwind, so
	// shutdownBackground would wait on them forever and the process would sit
	// there holding the daemon lock the successor is waiting for. The defer
	// that cancels it is registered below, AFTER shutdownBackground, so LIFO
	// puts the cancel before the drain that depends on it.
	ctx, cancelRun := context.WithCancel(ctx)
	// Heartbeat first: publish a fresh health record (stamped with THIS pid)
	// as the very first action, before the slower socket/subscriber setup, so
	// a status check during startup sees this daemon's beat — not a dead
	// predecessor's stale file left by a hard abort. Refreshed on a ticker
	// below; removed on clean shutdown so a graceful stop reads as gone.
	startedAt := d.opt.Clock.Now()
	// Resolve once, before anything can replace it: this is the identity the
	// heartbeat publishes and checkOwnBinary watches.
	if self, err := d.opt.ResolveSelf(); err == nil {
		d.exePath = self
	}
	// Before the first health beat can publish a state this contradicts: a
	// daemon started BY a sync recovery must not order another one.
	d.adoptFleetRecoveryMarker()
	// Before anything can process an event or reconcile a listing, so the
	// orchestrator is ignored from the first one on.
	d.loadOrchestrator()
	d.writeHealth(startedAt)
	// Through the throttle rather than around it: the first call always writes,
	// and going this way ARMS the interval so the next health beat does not
	// rewrite the row seconds later.
	d.maybeUpsertNode(startedAt, startedAt)
	if d.opt.StateDir != "" {
		defer func() { _ = daemonhealth.Remove(d.opt.StateDir) }()
	}

	// Background drain + native-resource release, registered BEFORE any fallible
	// setup so they run on EVERY Run return — including an early error return
	// below (e.g. control-socket setup). New() has already spawned initSemantic
	// via reloadEmbedder, so a bare early return would otherwise leave that
	// tracked goroutine touching the store/matcher while the caller closes them.
	// LIFO: shutdownBackground (drain) is registered last so it runs FIRST, then
	// the matcher/embedder Close.
	defer func() {
		if emb := d.embedderPort(); emb != nil {
			emb.Close()
		}
		if d.matcher != nil {
			d.matcher.Close()
		}
	}()
	defer d.shutdownBackground()
	// Registered after the drain so it runs before it (LIFO): the goroutines
	// shutdownBackground waits on are the ones this cancel releases.
	defer cancelRun()

	// Control socket: reload/wake nudges from front-ends and mcp.
	var ctl *control.Server
	if d.opt.ControlSocketPath != "" {
		var err error
		ctl, err = control.NewServer(d.opt.ControlSocketPath, func(k control.Kind) {
			select {
			case d.nudges <- k:
			default:
			}
		})
		if err != nil {
			return fmt.Errorf("control socket: %w", err)
		}
		defer ctl.Close()
	}

	// Event subscription with reconnect/backoff lives in its own goroutine.
	d.spawn(func() {
		err := logging.Guard("event-subscriber", func() error {
			return d.opt.Events.Subscribe(ctx, d.transitions)
		})
		if err != nil && ctx.Err() == nil {
			slog.Error("event subscriber terminated", "error", err)
		}
	})
	// The shared database's sync loop (turso only), likewise off the loop.
	if d.opt.FleetSync != nil {
		d.spawn(func() {
			_ = logging.Guard("fleet-sync", func() error {
				d.runFleetSync(ctx)
				return nil
			})
		})
	}

	d.startChatMesh(ctx)

	// Consume corrections that accumulated while the daemon was down (a
	// failed front-end nudge is non-fatal by design), and keep a slow
	// periodic sweep as a safety net.
	logging.Guard("startup-corrections", func() error {
		d.processCorrections(ctx)
		d.processLLMRetries(ctx)
		d.expireStaleLLMWork(ctx)
		// Confirmation of an unattended hand-out is an in-flight "agent went
		// working" observation, so a restart loses it for hand-outs that WERE
		// taken up. Give every outstanding one a full grace window again rather
		// than reclaiming — and re-sending — work an agent is doing right now.
		if err := d.opt.Store.TouchTaskReservations(ctx, maxHandoutRestamps, d.opt.Clock.Now()); err != nil {
			slog.Warn("auto-send: hand-out ledger could not be re-stamped at startup", "error", err)
		}
		// A row still holding the transient 'auto_accepting' status was
		// abandoned mid-delivery by a crashed or replaced daemon. Return it to
		// the pending queue: left there it would be invisible to BOTH the
		// operator's queue and the auto-accept query (each filters on
		// 'escalated'), silently losing the escalation and stranding its agent
		// — the exact failure auto-accept exists to prevent. Safe even when the
		// delivery had actually landed before the crash: the row must clear the
		// whole guard chain again, and Guard 3 sees the changed pane and
		// dismisses it as stale rather than answering twice.
		if n, err := d.opt.Store.ReclaimAbandonedAutoAccepts(ctx); err != nil {
			slog.Warn("auto-accept: abandoned claims could not be reclaimed at startup", "error", err)
		} else if n > 0 {
			slog.Info("auto-accept: returned abandoned claims to the pending queue", "count", n)
		}
		d.reconcileAttentionPublishing(ctx, true)
		// The agent-action queue is recovered and drained LAST at startup,
		// deliberately.
		//
		// Ordering against processCorrections does not matter here — the
		// withholding filter, not the call order, is what stops a correction
		// being processed ahead of its own delivery; the order in the sweep and
		// nudge tails is a latency optimization, so the unblock check arms in
		// the same pass. What DOES matter is not delaying reconcileAttention:
		// an attention event arriving while this block runs races the reconcile
		// for the same episode, and every extra millisecond ahead of it widens
		// that window. (The race is pre-existing and not fixed here; this only
		// declines to make it worse.)
		if requeued, failed, err := d.opt.Store.ReclaimRunningAgentActions(ctx, d.opt.Clock.Now()); err != nil {
			slog.Warn("agent actions: abandoned claims could not be reclaimed at startup", "error", err)
		} else {
			if requeued > 0 {
				slog.Info("agent actions: returned abandoned claims to the queue", "count", requeued)
			}
			if failed > 0 {
				// Never replayed: the keystrokes may already have landed, and
				// answering twice is worse than not answering.
				slog.Warn("agent actions: claims abandoned mid-delivery were failed rather than retried; check those agents",
					"count", failed)
			}
		}
		d.processAgentActions(ctx)
		return nil
	})
	// Tells an orchestrator that anything it held in memory about this daemon
	// (in-flight captures, pending consults) is gone, so it re-surveys.
	d.emitStream(ctx, domain.StreamDaemonStarted, domain.StreamStr("version", buildinfo.Version))
	// A daemon started with the orchestrator configured does not wait a minute
	// for the first sweep to create it.
	d.startOrchestratorPass(nil)
	sweep := time.NewTicker(time.Minute)
	defer sweep.Stop()

	// Heartbeat ticker: refresh the health record (written once above at
	// startup) so out-of-process status/TUI can tell a live, progressing
	// daemon from a hung one.
	heartbeat := time.NewTicker(daemonhealth.HeartbeatInterval)
	defer heartbeat.Stop()

	// Fires at the TUI's own poll rate but only ACTS while a TUI is
	// registered, so an install nobody is watching pays nothing for it —
	// see rosterDemand.
	rosterTick := time.NewTicker(rosterTickInterval)
	defer rosterTick.Stop()

	slog.Info("daemon running", "version", buildinfo.Version)
	close(d.started)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			// Checked on the heartbeat rather than the 1-minute sweep: until
			// the handoff happens every consult this daemon runs comes back
			// empty, so the window is worth keeping short. It costs one Stat.
			if d.checkOwnBinary() {
				return nil
			}
			// Same beat, deliberately AFTER the binary check: a daemon whose
			// binary is gone should hand over to the NEW build rather than
			// restart itself as the old one, and checkFleetSyncWedged stands
			// down on handedOff for exactly that.
			//
			// No `return` here, unlike the check above: this one ORDERS a
			// `hap daemon --restart`, which stops this process itself. Until
			// that signal arrives this daemon is still the herd's only
			// monitor, and exiting early would only widen the gap.
			d.checkFleetSyncWedged()
			d.writeHealth(startedAt)
			d.maybeUpsertNode(startedAt, d.opt.Clock.Now())
			// Bound the captured stderr log for a daemon that never restarts.
			// OpenStderrLog only checks at spawn, so without this a long-lived
			// process grows it without limit. Two cheap Stats, same as above.
			if d.opt.StateDir != "" {
				daemonhealth.RotateOwnStderrIfNeeded(d.opt.StateDir)
			}
		case <-rosterTick.C:
			logging.Guard("roster-tick", func() error {
				d.startRosterTickPass(ctx)
				return nil
			})
		case <-sweep.C:
			logging.Guard("periodic-sweep", func() error {
				// Self-throttled to once a day and does its work on a
				// background goroutine; the call itself is a clock compare.
				d.maybeRunRetentionSweep(d.opt.Clock.Now())
				d.maybePruneStream(d.opt.Clock.Now())
				// Ahead of processCorrections: a delivered reply flips its
				// correction's Sent flag, and processCorrections both READS
				// that flag (to arm the unblock check) and marks the row
				// processed for good.
				d.processAgentActions(ctx)
				d.processCorrections(ctx)
				d.processLLMRetries(ctx)
				d.expireStaleLLMWork(ctx)
				// One agent listing feeds all three passes: auto-accept
				// answers escalations that have waited too long, the
				// reconcile re-drives parked episodes, then the idle poll
				// hands a pending task to agents that have been idle too
				// long.
				agents, err := d.opt.Herdr.ListAgents(ctx)
				if err != nil {
					slog.Error("sweep: listing agents failed", "error", err)
					return nil
				}
				// The reconciliation half of the roster: this listing is the
				// only thing that can see an agent that VANISHED, which no
				// per-agent event ever reports.
				d.publishRoster(ctx, agents)
				// The orchestrator is in the roster above and in no pass below
				// but processChat, which wakes it when a message names it; this
				// listing is also what tells whether it still exists.
				d.observeOrchestrator(ctx, agents)
				d.startOrchestratorPass(agents)
				everyone := agents
				agents = d.withoutOrchestrator(agents)
				// Ahead of the reconcile and the idle poll: an escalation
				// accepted this tick no longer blocks its agent's
				// hasOpenEscalation guard, so the same sweep can move it on.
				//
				// But an agent that just RECEIVED an auto-accepted reply is
				// withheld from both later passes for this tick. Its pane has
				// input in flight that herdr has not reported acted on yet, and
				// clearing the escalation is precisely what stops those passes
				// from skipping it — so without this, a parked agent could take
				// the reply and an idle task hand-out microseconds apart,
				// before its TUI had even repainted. The next sweep sees the
				// settled state and proceeds normally.
				passStart := d.opt.Clock.Now()
				delivered := d.autoAcceptEscalations(ctx, agents)
				// Right after the pass it depends on: what it left pending is
				// what an orchestrator is told about.
				d.startAnnouncePass(passStart)
				rest := withoutAgents(agents, delivered)
				d.reconcileAttentionWith(ctx, rest)
				d.autoSendIdleTasks(ctx, rest)
				// Last, and off the loop. Handed BOTH slices: the whole
				// listing is what the deferral map is pruned against (an
				// agent withheld from rest has not vanished), while only
				// rest may be touched this tick. After autoSendIdleTasks
				// so d.idleSince is refreshed — the settle window reads it.
				d.startSessionSyncRetryPass(agents, rest)
				// The whole listing, orchestrator included, not rest: a
				// message is searched for mentions once, so an agent left out
				// here would never hear of its own. chatAfterSend holds back one just answered.
				d.processChat(ctx, everyone)
				return nil
			})
		case tr := <-d.transitions:
			logging.Guard("pipeline", func() error {
				d.handleTransition(ctx, tr)
				return nil
			})
		case tr := <-d.delayedTr:
			logging.Guard("pipeline", func() error {
				d.handleAttention(ctx, tr)
				return nil
			})
		case <-d.opt.SyncEvents:
			// Rows from other nodes just arrived: an operator elsewhere may have
			// filed an action, a correction or an LLM retry for one of THIS
			// node's agents. Drain the queues as a nudge would — but not the
			// attention reconcile, which lists agents and belongs to the sweep.
			logging.Guard("sync-event", func() error {
				d.processAgentActions(ctx)
				d.processCorrections(ctx)
				d.processLLMRetries(ctx)
				d.expireStaleLLMWork(ctx)
				d.pokeChatMesh()
				return nil
			})
		case kind := <-d.nudges:
			logging.Guard("nudge", func() error {
				switch kind {
				case control.KindFleetPush:
					// Returns WITHOUT draining anything, and the early return
					// is the point rather than an optimization — see
					// control.KindFleetPush. A nil channel is the local
					// engine, where there is nothing to push.
					if d.fleetPushNow != nil {
						select {
						case d.fleetPushNow <- struct{}{}:
						default: // one pending push already covers this row
						}
					}
					return nil
				case control.KindChat:
					d.pokeChatMesh()
					d.processChat(ctx, nil)
					return nil
				case control.KindReload:
					d.reload()
				case control.KindReembed:
					// Operator-requested re-compute: force a fresh embedder
					// (clean degraded latch) and re-run the semantic init.
					d.reloadWith(true)
				}
				// processAgentActions runs BEFORE reconcileAttention, which is
				// what lets the capture executor claim its parked episode
				// ahead of the reconcile — see captureLiveAgent.
				d.processAgentActions(ctx)
				d.processCorrections(ctx)
				d.processLLMRetries(ctx)
				d.expireStaleLLMWork(ctx)
				d.reconcileAttention(ctx)
				return nil
			})
		case res := <-d.taskReclaimResults:
			d.handleTaskReclaimOutcome(ctx, res)
		case res := <-d.llmResults:
			logging.Guard("llm-result", func() error {
				d.handleLLMOutcome(ctx, res)
				return nil
			})
		case res := <-d.actionReviewResults:
			logging.Guard("action-review-result", func() error {
				d.handleActionReviewOutcome(ctx, res)
				return nil
			})
		case res := <-d.taskListReviewResults:
			logging.Guard("task-list-review-result", func() error {
				d.handleTaskListReviewOutcome(ctx, res)
				return nil
			})
		case res := <-d.taskGenResults:
			logging.Guard("task-gen-result", func() error {
				d.handleTaskGenOutcome(ctx, res)
				return nil
			})
		case res := <-d.sweepResults:
			logging.Guard("sweep-result", func() error {
				d.handleSweepOutcome(ctx, res)
				return nil
			})
		case res := <-d.learnResults:
			logging.Guard("learn-from-user-result", func() error {
				d.handleLearnOutcome(ctx, res)
				return nil
			})
		case res := <-d.rerankResults:
			logging.Guard("rerank-result", func() error {
				d.handleRerankOutcome(ctx, res)
				return nil
			})
		}
	}
}

// captureLiveAgent resolves an operator's capture request against the daemon's
// current live view, then feeds the current parked state into the same delayed
// capture pipeline as a real Herdr event. It intentionally bypasses only the
// reconcile episode/open-escalation guards; downstream duplicate and safety
// checks remain authoritative.
//
// Its refusals are RETURNED rather than logged. They used to reach nobody: the
// request arrived as a fire-and-forget control nudge with no reply channel, so
// an operator who typed the wrong name, or caught an agent mid-work, was told
// their capture was queued and then watched nothing happen. As a queued action
// the same two refusals are the row's error, and `hap capture` prints them.
//
// "Done" here means SCHEDULED, not classified: scheduleCapture arms a timer for
// the configured capture delay and the pipeline runs later on delayedTr. That
// is the same promise the CLI has always printed ("capture queued for …"), and
// it is what keeps the caller's wait sub-second.
func (d *Daemon) captureLiveAgent(ctx context.Context, target string) (domain.CaptureResult, error) {
	// The operator's spelling may be the short NAME, which only the store can
	// map. Resolving it here rather than at the requesting surface is what the
	// Target column already promises ("a pane id, an agent id, or the
	// operator-assigned short name … resolved by the DAEMON"), and it is the
	// half of this move that is easy to drop: the pane-id case works without
	// it, so a test that never names an agent would not notice `hap capture
	// reviewer` had stopped resolving. An unknown target passes through
	// unchanged, so the id forms still match below.
	resolved, err := d.opt.Store.ResolveAgent(ctx, target)
	if err != nil {
		return domain.CaptureResult{}, fmt.Errorf("%w: resolving %q: %v", errActionTransient, target, err)
	}
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		// The listing, not the request, is what failed — worth another pass
		// before telling the operator their target does not exist.
		return domain.CaptureResult{}, fmt.Errorf("%w: listing agents: %v", errActionTransient, err)
	}
	for _, tr := range agents {
		if tr.AgentID != resolved && tr.PaneID != resolved {
			continue
		}
		switch tr.Status {
		case "blocked", "idle", "done":
		default:
			return domain.CaptureResult{}, fmt.Errorf(
				"agent %q is %s; capture requires blocked, idle, or done", target, tr.Status)
		}
		tr.ManualCapture = true
		// Reconciliation runs immediately after the action drain (see Run's
		// nudge arm, where processAgentActions precedes reconcileAttention).
		// Claim the parked episode first so reconcile cannot coalesce a
		// provenance-less transition over this explicit request.
		d.mu.Lock()
		d.episodeHandled[tr.PaneID] = true
		d.mu.Unlock()
		slog.Info("manual capture queued", "agent", tr.AgentID, "pane", tr.PaneID, "status", tr.Status)
		d.scheduleCapture(ctx, tr)
		return domain.CaptureResult{AgentID: tr.AgentID, PaneID: tr.PaneID, Status: tr.Status}, nil
	}
	return domain.CaptureResult{}, fmt.Errorf("no live agent matches %q", target)
}

// handleTransition evaluates one agent-status transition end to end.
func (d *Daemon) handleTransition(ctx context.Context, tr domain.AgentTransition) {
	now := d.opt.Clock.Now()

	// Before anything can return early: an agent whose status changed is an
	// agent a front end is about to render differently, and every early exit
	// below is a case where nothing else will publish it until the sweep.
	d.noteRosterTransition(ctx, tr)

	// The orchestrator is seen (the roster above shows it) but never named,
	// captured, classified or audited: disabling alone would still do all
	// three on every event.
	if d.isOrchestrator(tr) {
		return
	}

	// Auto-generate a short friendly name on first sight — for EVERY
	// observed transition, including "detected" discovery events and
	// "working", so a brand-new agent is named the moment it appears, not
	// only when it first needs attention (insert-if-absent, so operator
	// renames are never clobbered).
	if _, err := d.opt.Store.EnsureAgentName(ctx, tr.AgentID); err != nil {
		slog.Warn("agent name generation failed", "agent", tr.AgentID, "error", err)
	}

	switch tr.Status {
	case "working":
		// A transition to working that we did not cause means the human
		// interacted: the runaway consecutive counter resets (FR-019).
		// While the agent is rate-paused nothing automated can have caused
		// the transition, so it always counts as human check-in.
		rate, err := d.opt.Store.GetAgentRate(ctx, tr.AgentID)
		paused := err == nil && rate.Paused
		d.mu.Lock()
		last, ours := d.lastAutoSend[tr.AgentID]
		// A noop decision sends nothing, but an agent resuming right after
		// one is self-flapping, not human-driven: without this the flap
		// would reset the runaway counter and a noop rule could fire
		// silently forever (D3).
		if ln, ok := d.lastAutoNoop[tr.AgentID]; ok && (!ours || ln.After(last)) {
			last, ours = ln, true
		}
		d.mu.Unlock()
		// A REPLAYED status is a snapshot, not a transition: an agent hap
		// prompted a minute ago and that has worked ever since reads
		// "working" there too, and counting that as a check-in would reset
		// the runaway counter across the herd on every herdr events_lost.
		if !tr.Replayed && (paused || !ours || now.Sub(last) > 10*time.Second) {
			d.registerHumanInteraction(ctx, tr.AgentID)
		}
		// The agent resumed: a pending delayed capture would read a pane
		// that moved on (the consuming recent-delta still holds the old
		// menu AND the answer) — activity supersedes it.
		d.cancelCapture(tr.PaneID)
		// Same for an in-flight action review: its situation no longer
		// stands, whoever caused the resume. registerHumanInteraction below
		// also cancels, but only when the resume counts as human — a
		// self-flap within 10s of our own last auto action would otherwise
		// leave the flight live, and a late "@noop" outcome (which skips the
		// staleness re-read) would stamp audit/rate side effects for a
		// pane that already moved on.
		d.cancelPreDeliveryReviewExcept(ctx, tr.AgentID, "")
		// Same for an in-flight signature re-rank: its verdict would resume a
		// decision about a screen that has already moved on.
		d.cancelRerank(tr.AgentID)
		// Genuine progress ends the pane's parked episode: re-arm the
		// subscribe-time reconcile so a fresh block/idle/done is surfaced (#49).
		// The agent is working again, so it is no longer idle and no longer
		// holds an auto-send claim (whether or not the claimed task is what set
		// it working — a claim only reserves the daemon's INTENT, never the
		// file, so dropping it strands nothing).
		d.mu.Lock()
		delete(d.episodeHandled, tr.PaneID)
		delete(d.followUpRecaptures, tr.PaneID)
		delete(d.idleSince, tr.AgentID)
		delete(d.episodeNoticeRaised, tr.AgentID)
		delete(d.autoTaskClaim, tr.AgentID)
		// The parked episode is over, so the next one may propose its own
		// hand-out: confirming the escalation is what set the agent working.
		// A genuinely new episode: the session-name sync gets its full patience
		// budget back, and its settle window starts again from the next park.
		delete(d.sessionSyncDeferred, tr.AgentID)
		d.mu.Unlock()
		// A snooze says "this agent has nothing left to do, stop asking about
		// its queue". It is working, so that is no longer true — and clearing
		// it here rather than making the operator do it is the whole difference
		// between snooze and disable (#526): a pane reused for new work must
		// not carry a quiet switch its last tenant earned.
		//
		// The STATEMENT runs on every working transition; only the WRITE is
		// conditional (ClearAgentSnoozeIfSet's WHERE), which is what keeps it
		// from arming the turso push debounce per turn boundary. Under a shared
		// engine that still costs one socket round trip per transition — judged
		// acceptable against a throttle here, because the cost of a LATE lift is
		// an agent silently withheld from the idle poll while it works.
		if lifted, err := d.opt.Store.ClearAgentSnoozeIfSet(ctx, tr.AgentID); err != nil {
			slog.Warn("snooze could not be lifted for a working agent",
				"agent", tr.AgentID, "error", err)
		} else if lifted {
			slog.Info("snooze lifted: the agent is working again", "agent", tr.AgentID)
		}
		// The agent is doing something, which is the ONLY evidence that an
		// unattended hand-out actually reached it (a successful `agent send`
		// only proves herdr accepted the keystrokes). Latch it here rather than
		// polling status in the sweep: an agent can take a task, finish it, and
		// park again between two sweeps and still deserves to be confirmed.
		// A failure leaves the row unconfirmed, so the sweep reclaims the task —
		// the safe direction, and it is re-sent rather than lost.
		if err := d.opt.Store.ConfirmTaskReservations(ctx, tr.AgentID, tr.TerminalID, now); err != nil {
			slog.Warn("auto-send: hand-out could not be confirmed", "agent", tr.AgentID, "error", err)
		}
		return
	case "idle", "done", "blocked":
		// Attention-requiring: the pane read is DELAYED so the agent TUI
		// has painted (an immediate read on the start event captures shell
		// scrollback, not the agent's screen). Bursts coalesce per pane —
		// the latest event wins and exactly one capture fires.
		d.scheduleCapture(ctx, tr)
		return
	default:
		// "detected" and unknown statuses: named above, nothing to act on.
		// "detected" is discovery (pane created / subscriber replay): a
		// fresh agent in this pane must get the full start settle again,
		// and any pending capture belongs to a previous tenant. A replay
		// on subscriber reconnect only costs one extra long settle.
		if tr.Status == "detected" {
			d.cancelCapture(tr.PaneID)
			// A judge run in flight belongs to the PREVIOUS tenant of this pane
			// for exactly the reason the capture does; its verdict would resume
			// a decision about a screen a different agent replaced.
			d.cancelRerank(tr.AgentID)
			d.mu.Lock()
			delete(d.captureStarted, tr.PaneID)
			d.mu.Unlock()
		}
		return
	}
}

// cancelCapture stops and forgets the pane's pending delayed capture —
// activity or discovery supersedes it. A closure that already started
// firing sees its map entry gone and bails (generation check).
func (d *Daemon) cancelCapture(paneID string) {
	d.mu.Lock()
	d.captureGen[paneID]++
	if p := d.pendingCapture[paneID]; p != nil {
		d.stopTimer(p.timer) // release the tracked bg slot, not a bare Stop
		delete(d.pendingCapture, paneID)
	}
	d.mu.Unlock()
}

// captureEntry is one pane's pending delayed capture; the pointer identity
// doubles as the generation token that closes the Timer.Stop race.
type captureEntry struct {
	timer        *time.Timer
	retryAuditID int64
}

// scheduleCapture (re)arms the pane's capture timer: a newer event cancels
// a pending one (latest wins). When the timer fires, the transition
// re-enters the main loop through delayedTr — nothing sleeps in Run.
func (d *Daemon) scheduleCapture(ctx context.Context, tr domain.AgentTransition) {
	d.scheduleCaptureIf(ctx, tr, nil)
}

// scheduleCaptureIf is scheduleCapture behind a precondition evaluated under
// d.mu, atomically with installing the capture; it reports whether the capture
// was scheduled. nil always schedules.
func (d *Daemon) scheduleCaptureIf(ctx context.Context, tr domain.AgentTransition, still func() bool) bool {
	cfg, _, _ := d.snapshot()
	d.mu.Lock()
	if still != nil && !still() {
		d.mu.Unlock()
		return false
	}
	if p := d.pendingCapture[tr.PaneID]; p != nil {
		d.stopTimer(p.timer)
		// A regular attention event may arrive while an operator-requested
		// retry is settling. Coalescing must not erase the retry intent, or
		// the resulting high-confidence decision could be auto-promoted.
		if tr.RetryAuditID == 0 {
			tr.RetryAuditID = p.retryAuditID
		}
	}
	// The start delay applies until the pane's FIRST capture actually
	// fires — a burst of events during startup keeps the longer settle.
	delay := cfg.CaptureDelay(tr.AgentType, !d.captureStarted[tr.PaneID])
	entry := &captureEntry{retryAuditID: tr.RetryAuditID}
	entry.timer = d.afterFunc(delay, func() {
		d.mu.Lock()
		current := d.pendingCapture[tr.PaneID] == entry
		if current {
			delete(d.pendingCapture, tr.PaneID)
			d.captureStarted[tr.PaneID] = true
		}
		d.mu.Unlock()
		if !current {
			// Superseded: Stop() lost the race with this func starting,
			// but the map entry identity says a newer capture owns the
			// pane now. Only the newest delivers.
			return
		}
		select {
		case d.delayedTr <- tr:
		case <-ctx.Done():
		}
	})
	if entry.timer == nil {
		// Daemon shutting down: drop this capture rather than leak an entry
		// whose timer will never fire (afterFunc refused to schedule).
		d.mu.Unlock()
		return false
	}
	d.pendingCapture[tr.PaneID] = entry
	d.mu.Unlock()
	return true
}

// reconcileAttention surfaces agents already parked in an attention state at
// (re)start/sweep time. herdr's pane.agent_status_changed subscription only
// delivers FUTURE transitions, so anything already blocked/idle/done before the
// daemon subscribed (restart, upgrade self-replace, kill→resume, resubscribe
// window) is otherwise invisible to the escalation path (#49). ListAgents reads
// live agent_status; each parked agent is re-driven through the normal
// capture→classify→escalate path (like applyLLMRetry) exactly once per parked
// episode. Runs on the sweep path, where ListAgents is already called.
func (d *Daemon) reconcileAttention(ctx context.Context) {
	d.reconcileAttentionPublishing(ctx, false)
}

// reconcileAttentionPublishing is reconcileAttention that may also record the
// listing it made.
//
// Publishing is opt-in per caller rather than automatic, because this function
// is also the NUDGE path — every operator action, and the daemon's own
// self-nudges, land here. Publishing on each of those made the roster a
// writer on the daemon's busiest path, competing for a store that hands out
// two connections and admits one writer at a time; the herd is already
// refreshed by the sweep every minute, and every two seconds while a TUI is
// open, so those publishes bought nothing and cost the daemon's own
// bookkeeping its turn at the lock.
//
// Startup passes true: it is the FIRST listing a freshly started daemon
// makes, and without it a new install shows an empty herd until the first
// sweep, since the front ends read the store and nothing else has written it.
func (d *Daemon) reconcileAttentionPublishing(ctx context.Context, publish bool) {
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		slog.Error("reconcile: listing agents failed", "error", err)
		return
	}
	if publish {
		d.publishRoster(ctx, agents)
	}
	d.reconcileAttentionWith(ctx, agents)
}

// reconcileAttentionWith is reconcileAttention over an agent listing the
// caller already has. The periodic sweep uses it so one `agent list` serves
// both the reconcile and the auto-send-when-idle poll.
func (d *Daemon) reconcileAttentionWith(ctx context.Context, agents []domain.AgentTransition) {
	// Every caller's listing, including the startup reconcile's, which runs
	// before the sweep's own filter ever does.
	agents = d.withoutOrchestrator(agents)
	// Before the parked-status filter: working agents must sync too, or a
	// busy agent on a recycled pane id keeps the stale AGE until it parks.
	d.syncTerminalIDs(ctx, agents)
	for _, a := range agents {
		switch a.Status {
		case "blocked", "idle", "done":
		default:
			continue
		}
		// Within-run guard: don't re-drive a still-parked episode every sweep.
		d.mu.Lock()
		handled := d.episodeHandled[a.PaneID]
		if !handled {
			d.episodeHandled[a.PaneID] = true
		}
		d.mu.Unlock()
		if handled {
			continue
		}
		// Durable guard: after a restart the in-memory set is empty, so an
		// escalation already open before the crash must not be re-raised.
		if d.hasOpenEscalation(ctx, a.AgentID) {
			continue
		}
		slog.Info("reconcile: re-driving parked agent", "agent", a.AgentID, "pane", a.PaneID, "status", a.Status)
		d.scheduleCapture(ctx, a)
	}
}

// syncTerminalIDs reconciles each live agent's herdr terminal id with its
// agent_names row, so an agent landing on a recycled pane id gets its
// created_at (the TUI AGE anchor) reset (issue #158). Piggybacks on the
// ListAgents call reconcileAttention already makes — no extra shell-outs.
// Best-effort: errors are logged and never abort the reconcile sweep.
func (d *Daemon) syncTerminalIDs(ctx context.Context, agents []domain.AgentTransition) {
	for _, a := range agents {
		if a.TerminalID == "" {
			continue // older herdr without terminal_id: keep today's behavior
		}
		reset, err := d.opt.Store.SyncAgentTerminalID(ctx, a.AgentID, a.TerminalID)
		if err != nil {
			slog.Warn("reconcile: terminal-id sync failed", "agent", a.AgentID, "error", err)
			continue
		}
		if reset {
			slog.Info("pane id recycled by a new terminal; agent age reset",
				"agent", a.AgentID, "terminal", a.TerminalID)
			d.resetRecycledPaneState(ctx, a)
		}
	}
}

// resetRecycledPaneState forgets everything the daemon remembered about the
// pane's PREVIOUS occupant, once herdr's terminal_id proves a different agent
// is behind it now. Pane ids are reused, and every one of these maps is keyed
// by pane or agent id — so without this a fresh agent inherits the dead one's
// bookkeeping:
//
//   - episodeHandled would still read "handled", so the new agent's first
//     parked episode is never reconciled — it simply sits there;
//   - captureStarted would still read "started", so its very first capture uses
//     the SHORT event delay instead of the long start delay, snapshotting a
//     half-painted TUI;
//   - a pending capture (and any in-flight action review) belongs to an agent
//     that no longer exists, and would deliver into the new one's pane;
//   - lastAutoSend/lastAutoNoop would misattribute the new agent's first
//     "working" transition to our own automation, suppressing the human
//     check-in that resets the runaway counter;
//   - a stale cwd would render the wrong {cwd} in its first task prompt.
func (d *Daemon) resetRecycledPaneState(ctx context.Context, a domain.AgentTransition) {
	// Cancel first, outside the lock these helpers take themselves: a pending
	// capture or review for the dead agent must not fire against the new one.
	d.cancelCapture(a.PaneID)
	d.cancelPreDeliveryReviewExcept(ctx, a.AgentID, "")
	d.cancelRerank(a.AgentID)

	d.mu.Lock()
	delete(d.episodeHandled, a.PaneID)
	delete(d.followUpRecaptures, a.PaneID)
	delete(d.captureStarted, a.PaneID)
	delete(d.paneCwds, a.PaneID)
	delete(d.lastAutoSend, a.AgentID)
	delete(d.lastAutoNoop, a.AgentID)
	delete(d.idleSince, a.AgentID)
	delete(d.episodeNoticeRaised, a.AgentID)
	// The notice cooldown survives a parked->working flip by design, so this
	// is one of only two places it is dropped: a recycled pane is a different
	// agent, and it has interrupted nobody yet.
	delete(d.noticeCooldownUntil, a.AgentID)
	delete(d.noticeSuppressionNoted, a.AgentID)
	delete(d.autoTaskClaim, a.AgentID)
	delete(d.backgroundWork, a.AgentID)
	delete(d.lastSweep, a.AgentID)
	d.forgetSessionRenamePushesLocked(a.AgentID)
	d.mu.Unlock()
	// The new tenant's mode is news even when it matches the old one's.
	d.forgetStreamScope(domain.AgentModeStreamScope(a.AgentID))
	// sweepInFlight is deliberately left alone: it is a live-goroutine claim
	// released by its owner's defer, and clearing it here would license a
	// second concurrent pane interaction.
}

// backgroundWorkMark is one positive observation that an agent is waiting on
// work it started itself, with the terminal it was seen on.
type backgroundWorkMark struct {
	terminalID string
	at         time.Time
}

// backgroundWorkFresh bounds how long one observation stands for.
//
// It only ever matters when NO capture has been taken since — a negative
// observation deletes the entry outright — so this is the answer to "the agent
// has gone completely quiet", not to "its shells finished". Comfortably wider
// than the one-minute sweep so an ordinary quiet spell does not lapse it, and
// narrow enough that a genuinely finished agent is unprotected within minutes.
// Accepted limit: an agent whose background work prints NOTHING for this long
// stops being recognized and its hand-out is reclaimed exactly as before.
const backgroundWorkFresh = 5 * time.Minute

// noteBackgroundWork records whether this capture positively shows the agent
// waiting on work it started.
//
// situation.Content is the RAW pane (classify.Classify stores it unstripped),
// which is the same fact queueNoticeWithheld relies on, so this costs nothing
// beyond the predicate itself.
func (d *Daemon) noteBackgroundWork(s domain.Situation, tr domain.AgentTransition, now time.Time) {
	running := domain.BackgroundWorkRunning(s.AgentType, s.Content)
	d.mu.Lock()
	defer d.mu.Unlock()
	if !running {
		delete(d.backgroundWork, s.AgentID)
		return
	}
	d.backgroundWork[s.AgentID] = backgroundWorkMark{terminalID: tr.TerminalID, at: now}
}

// backgroundWorkFor reports whether this agent was RECENTLY seen waiting on
// work it started itself.
//
// Absence, staleness and a foreign terminal all answer false, which is the
// contract domain.BackgroundWorkRunning states: false is UNKNOWN, and every
// caller must behave exactly as it did before on it.
//
// The tenancy compare fails OPEN on an empty terminal id, the way recycledSince
// does and for the same reason: event-socket transitions carry none, so a
// strict compare would veto nearly every real observation. A recycle this
// daemon actually observes drops the entry in resetRecycledPaneState.
func (d *Daemon) backgroundWorkFor(a domain.AgentTransition, now time.Time) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	mark, ok := d.backgroundWork[a.AgentID]
	if !ok || now.Sub(mark.at) > backgroundWorkFresh {
		return false
	}
	return mark.terminalID == "" || a.TerminalID == "" || mark.terminalID == a.TerminalID
}

// hasOpenEscalation reports whether the agent already has an unresolved
// escalation (an audit_log row still in status 'escalated'). Fails safe: on a
// store error it returns true so reconcile skips rather than risk a duplicate.
func (d *Daemon) hasOpenEscalation(ctx context.Context, agentID string) bool {
	// Asked of the store rather than filtered here: PendingEscalations is the
	// FLEET queue, and an agent id is a pane id that repeats on every machine
	// sharing it, so matching e.AgentID in Go would read another node's open
	// question as this agent's. Fails closed on error, as before.
	open, err := d.opt.Store.HasOpenEscalation(ctx, agentID)
	if err != nil {
		slog.Warn("reconcile: pending-escalation check failed", "agent", agentID, "error", err)
		return true
	}
	return open
}

// duplicatePendingEscalation reports whether the captured situation repeats an
// escalation the operator has not yet handled — so re-raising it would ask the
// same question twice. Herdr re-delivers an attention event for one agent after
// a delay (the agent flips done->idle when the operator reads the pane), and
// the exact-string check it replaces missed those re-fires because the pane's
// volatile chrome (a spinner tick, an elapsed/countdown counter) had moved on.
//
// The key is agent + agent type + the NORMALIZED pane content
// (domain.NormalizeForDedup elides that chrome, and deletes Claude's ※-led
// recap/tip blocks, which appear on their own on a settled screen). The agent
// status is deliberately excluded — it is the field that legitimately CHANGES
// between the duplicates — and so are trigger() (which embeds it) and
// situation_type (which the classifier DERIVES from it). A capture whose
// tail-anchored window merely shifted (an appearing note block pushed old
// text off the head) is also recognized, via a suffix compare gated on both
// captures filling at least half of snapshotMaxRunes. See
// domain.DuplicatesPendingEscalation.
//
// It runs only where escalations are raised (escalate() and the
// pane-read-failure path), NOT before the decision core: the rate guard, retry
// ceiling, and shadow-mode learning all work by re-processing repeated
// identical events, so suppressing those would bypass a safety control.
//
// It is the content-level sibling of hasOpenEscalation (which is
// pane/agent-level and used by the reconcile sweep): finer, so a genuinely new
// situation on a pane that already has an open escalation still gets processed.
// The pane excerpt is truncated exactly as the write paths store it so the
// comparison lines up.
//
// Fails OPEN (returns false) on a store error — the opposite of
// hasOpenEscalation. Dropping a real event silently is worse than
// re-processing one, so on doubt the event proceeds to escalate rather than
// being ignored (the "never a silent drop" architecture rule).
// Escalation duplicate-ask tuning is a HARD CONSTANT, not operator config: a
// bad value silently drops or duplicates escalations, and there is no legitimate
// reason to tune it per deployment.
const (
	// escalationDedupWindow is how long a just-resolved escalation still
	// suppresses a duplicate re-fire of the same situation. Herdr re-delivers an
	// attention event for one agent after a delay (the agent flips done->idle
	// when the operator reads the pane); once the operator accepts the first
	// escalation it leaves the still-pending set, so without this window the
	// re-fire would raise a second, duplicate escalation. Measured from when the
	// escalation was raised; still-pending escalations dedup regardless of age —
	// only resolved ones are time-gated.
	//
	// 10 minutes rather than the original 5: measured live (2026-08-17) against a
	// real herd, the re-fire of a just-resolved situation regularly lands well
	// past the 5-minute mark, because the delay is set by when the OPERATOR next
	// looks at the pane, not by anything the daemon controls. A window shorter
	// than that gap lets the re-fire raise a second, duplicate escalation for a
	// question the operator has already answered.
	escalationDedupWindow = 10 * time.Minute
	// escalationDedupJitterPercent is how much two large pane captures may differ
	// (0-100) and still count as the same screen for the duplicate-ask check —
	// absorbing residual TUI jitter the normalizer misses. It applies ONLY to
	// large tail-window captures (>= half the snapshot cap); small captures still
	// require an exact match so two short but distinct questions never collapse.
	escalationDedupJitterPercent = 5
	// staleDeferredSendJitterPercent is how much a situation's salient may drift while
	// a deferred send waits (LLM consult, action review) and still count as the
	// same standing situation — see domain.SignatureHeldStill, which applies it
	// only after the exact hash compare has already failed and only to
	// UNSTRUCTURED pane-tail salients. Unlike the dedup constant it carries no
	// minimum-capture gate: a small pane-tail salient that barely changed is still
	// the screen that was decided.
	//
	// Deliberately looser than escalationDedupJitterPercent and deliberately a
	// SEPARATE constant: a consult runs for seconds to minutes of status-line
	// repaint (spinner, elapsed time, token counters), far longer than the window
	// the duplicate-ask check spans, and tuning one must never loosen the other.
	//
	// 15 sits in a measured band at the DEFAULT ~500-rune salient window: an
	// ordinary status-line repaint lands 9-13% away, while the nearest pane-tail
	// false accept — the same scrollback with only the question line swapped — is
	// 21% away and a different command 29%
	// (TestLLMConsultRejectsSwappedQuestionOnSharedScrollback pins the lower
	// edge). Note the band narrows if embedding.pane_salient_chars is raised far
	// above the default: a longer window dilutes a changed question line into
	// more unchanged scrollback. Structured salients (approval verb + options,
	// choice options, error summary) don't take this path at all — a one-word
	// target swap there stays ~86% similar, so they require an exact match
	// (domain.StructuredSalient; the test-vs-live collision from PR #230).
	//
	// SECOND CALLER, and a much longer window: the aged-escalation auto-accept
	// pass (autoaccept.go) reuses this same constant to ask whether a situation
	// held still across a wait measured in MINUTES-to-hours rather than the
	// seconds-to-minutes a consult spans. Reusing it is deliberate — one
	// semantics, one comparator, no drift between two staleness checks that ask
	// the identical question — but it means retuning this value silently
	// retunes how readily hap answers an escalation with no human present.
	// Weigh both call sites before changing it.
	staleDeferredSendJitterPercent = 15
)

func (d *Daemon) duplicatePendingEscalation(ctx context.Context, s domain.Situation) bool {
	resolvedSince := d.opt.Clock.Now().Add(-escalationDedupWindow)
	pending, err := d.opt.Store.PendingEscalationExcerpts(ctx, s.AgentID, s.AgentType, resolvedSince)
	if err != nil {
		slog.Warn("duplicate-escalation check failed; processing event",
			"agent", s.AgentID, "pane", s.PaneID, "error", err)
		return false
	}
	// The excerpt is cut exactly as the stored rows were (truncateExcerpt), or the
	// exact-match compare below could never fire for an aggregate. The snapshotCap
	// ARGUMENT stays snapshotMaxRunes on purpose: there it is the "this is a large
	// tail window" threshold that gates the two fuzzy paths, not a storage budget —
	// passing the larger aggregate budget would silently switch those paths off for
	// exactly the captures most likely to need them.
	return domain.DuplicatesPendingEscalation(s.Type, s.AgentType,
		truncateExcerpt(s.Content), snapshotMaxRunes,
		escalationDedupJitterPercent, pending)
}

// duplicateAskBeforeLLM reports whether a would-be escalation for this situation
// is already awaiting the operator — the SAME verdict escalate() reaches, asked
// early enough to skip an LLM subprocess whose only possible product is that
// duplicate escalation.
//
// It exists because the duplicate check inside escalate() runs too late for the
// task-generation path: generateTask shells out to the operator's LLM CLI (tens
// of seconds to minutes, with tool calls, in the agent's cwd) and its outcome
// funnels back through escalate(), which then discards it. Measured live
// (2026-08-17) on a single agent in one morning: 14 task-generation subprocesses
// produced 8 escalations — six full runs executed purely to be thrown away.
// HasPendingLLMConsult does not cover this: it blocks only CONCURRENT
// generations, never sequential ones.
//
// It mirrors escalate()'s guard exactly, INCLUDING the auto-dismiss precedence:
// a proven-gone or disabled agent must still reach escalate(), so its lifecycle
// decision is recorded as a dismissal in history rather than hidden behind an
// opaque "duplicate".
//
// WHY THIS IS SAFE — and the reason is VERDICT EQUIVALENCE, not "the gated path
// only escalates". That weaker-sounding rule is the tempting one and it is
// FALSE: escalate() does not end at the audit row, it ends at
// maybeFSPAcceptNow, which under [full_self_prompting] enabled +
// accept_generated_task claims the row and DELIVERS the generated task to the
// pane. So with that mode on, a generated-task escalation is precisely a
// potential send. What makes the early gate sound is that escalate() applies
// this same verdict BEFORE the audit write and before the FSP hook — so a
// situation this helper suppresses could never have reached the delivery
// either. The set of suppressed situations is identical; only the LLM
// subprocess in between is skipped.
//
// Do NOT restate this as "safe to gate any path that can only escalate" — with
// full self-prompting on, EVERY escalation is a potential pane delivery, so that
// rule gives the wrong answer for any other call site.
//
// consultLLM is deliberately NOT gated, and there the difference is real rather
// than cosmetic: handleLLMOutcome can promote a consult to a SEND on a path that
// does NOT run escalate()'s dedup first, so a situation whose escalation would
// be a duplicate may still be legitimately auto-answered. Gating it would
// convert that answer into silence and leave the agent blocked — the same
// reasoning escalate() gives for not gating before decideAndAct. It also costs
// nothing to leave it out: every wasted call measured above was a task
// generation, not a consult.
// The two checks are ordered cheapest-first, which escalate() cannot do because
// it needs the auto-dismiss reason either way: duplicatePendingEscalation is a
// local SQLite read, while escalationAutoDismissReason costs a herdr ListAgents
// round-trip on the main loop. Since both must hold, testing the cheap one first
// leaves the common (non-duplicate) case paying only the query.
func (d *Daemon) duplicateAskBeforeLLM(ctx context.Context, s domain.Situation) bool {
	if !d.duplicatePendingEscalation(ctx, s) {
		return false
	}
	return d.escalationAutoDismissReason(ctx, s.AgentID) == ""
}

// ignoreDuplicate audits a no-op for an event whose situation already has a
// matching pending escalation awaiting the operator. Shared by escalate() and
// the pane-read-failure path so both routes record duplicates the same way.
func (d *Daemon) ignoreDuplicate(ctx context.Context, s domain.Situation,
	tr domain.AgentTransition, now time.Time) {
	d.audit(ctx, domain.AuditRecord{
		AgentID: s.AgentID, AgentType: s.AgentType, Trigger: trigger(tr),
		SituationType: s.Type, Action: "ignored", Status: domain.AuditStatusIgnored,
		Rationale:   "duplicated event",
		PaneExcerpt: truncateExcerpt(s.Content),
		CreatedAt:   now,
	})
	slog.Info("ignored duplicate event: matching pending escalation exists",
		"agent", s.AgentID, "pane", s.PaneID, "situation", s.Type)
}

// handleAttention is the post-delay half of the pipeline: the classification
// pane read and everything after it. It runs on the main loop (via
// delayedTr) and re-derives its inputs at fire time, so every gate — kill
// switch, rate guard, retry ceiling — applies AFTER the delay.
func (d *Daemon) handleAttention(ctx context.Context, tr domain.AgentTransition) {
	// Also here, for a delayed capture scheduled before the identity was known.
	if d.isOrchestrator(tr) {
		return
	}
	_, _, cls := d.snapshot()
	now := d.opt.Clock.Now()
	// Insert-if-absent; the transition handler already named the agent,
	// this just re-reads (and covers rows racing a clear-data).
	agentName, err := d.opt.Store.EnsureAgentName(ctx, tr.AgentID)
	if err != nil {
		slog.Warn("agent name generation failed", "agent", tr.AgentID, "error", err)
	}

	pane, err := d.opt.Herdr.ReadPane(ctx, tr.PaneID, d.opt.PaneReadLines)
	if err != nil {
		// Herdr unreachable / pane read failure: no automated action, log,
		// notify (FR-023); the subscriber's backoff handles reconnection.
		slog.Warn("pane read failed; taking no action", "pane", tr.PaneID, "error", err)
		// Route even this unclassifiable failure through escalate() so its
		// lifecycle auto-dismiss and dedup rules are identical to every other
		// escalation. The unreadable pane has no excerpt, so the normalized
		// dedup's empty-content fallback keys on the situation type.
		failed := domain.Situation{
			AgentID: tr.AgentID, AgentType: tr.AgentType, PaneID: tr.PaneID,
			Type: domain.SituationUnclassifiable,
		}
		d.escalate(ctx, failed, domain.SignatureResult{}, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonHerdrUnreachable,
			Rationale: err.Error(),
		}, tr, now)
		return
	}

	// Align the agent's short name with its Claude conversation name, both
	// directions, while the capture is in hand — Path 1 costs no shell-out at
	// all here. Off unless [agents] sync_claude_session_name is set, and it
	// deliberately runs BEFORE classification so a rename is not gated on the
	// pane happening to classify into a situation.
	agentName = d.syncClaudeSessionName(ctx, tr, agentName, pane)

	situation := cls.Classify(tr.AgentType, tr.Status, pane)
	situation.AgentID = tr.AgentID
	situation.PaneID = tr.PaneID
	situation.TabID = tr.TabID
	situation.WorkspaceID = tr.WorkspaceID
	situation.RetryAuditID = tr.RetryAuditID
	// Carry the captured terminal identity so an unattended delivery can prove,
	// just before it sends, that the pane still hosts the agent it captured.
	situation.TerminalID = tr.TerminalID
	// Keep herdr's reported agent_status with the situation: downstream
	// sites (the async LLM path) must render the REAL status in triggers,
	// never a fabricated one.
	situation.Status = tr.Status
	if situation.AgentType == "" {
		situation.AgentType = "unknown"
	}

	// Noted from the capture that is already in hand, and from the CLASSIFY
	// path rather than escalate(): the prompt this reads is one hap answers by
	// itself once the rule graduates, so by the time it matters most it never
	// reaches an escalation at all.
	d.noteAgyWorkspace(ctx, situation, agentName, pane)

	// Same chokepoint and the same argument: read off the capture already in
	// hand, so the reclaim sweep can ask "is this parked agent actually busy?"
	// without a herdr round trip on the main loop.
	d.noteBackgroundWork(situation, tr, now)

	// And again: the mode is in the footer of the capture already in hand.
	d.noteAgentMode(ctx, tr, agentName, pane)

	// Multi-tab MCQ forms show one question at a time: sweep the remaining
	// tabs (Right-arrow protocol) so the signature, the escalation, and the
	// LLM consult all describe the WHOLE form, not question 1 of N. The
	// sweep is pane interaction and runs off the main loop; its outcome
	// re-enters decideAndAct. It is gated like any automation — kill
	// switch, rate pause, never-auto patterns — BEFORE the first keystroke, and
	// degrades to single-frame when the adapter cannot send keystrokes.
	if situation.Type == domain.SituationChoice && situation.EffectiveAnswerCount() > 1 {
		if ks, ok := d.opt.Herdr.(ports.KeystrokeSender); ok && d.sweepAllowed(ctx, situation) {
			d.startSweep(ctx, ks, situation, tr, agentName)
			return
		}
	}

	d.decideAndAct(ctx, situation, tr, agentName, now)
}

// snapshotMaxRunes caps stored Current/Original Situation pane snapshots.
// Captures keep the tail because shell/CLI results and prompts land at the
// bottom; older scrollback is discarded first.
const snapshotMaxRunes = 4000

// excerptTruncationMarker prefixes a capture that truncateTailRunes had to cut.
// It is a shared constant because readers depend on it: a truncated multi-tab
// aggregate can lose its "[question 1/N]" head entirely, and the only remaining
// evidence that the row is a MANGLED capture rather than a different kind of
// capture is this prefix (see mcqFormHeldStill).
const excerptTruncationMarker = "…"

// aggregateMaxRunes is the excerpt budget for a SWEPT MULTI-TAB capture, which
// snapshotMaxRunes is the wrong cap for in a way that silently disables
// auto-accept.
//
// truncateTailRunes keeps the TAIL, which is right for shell output and prompts
// — the actionable part is at the bottom. An aggregate is the one capture whose
// HEAD is load-bearing: AggregatedMCQFrames reads the tab total from the FIRST
// "[question 1/N]" marker and requires N markers to follow it, so shearing the
// head off makes the whole capture unparseable. mcqFormHeldStill then refuses it
// as heldStillUnevaluable on EVERY sweep, which is a permanent stall: the row is
// never delivered and never dismissed, and the refusal only logs at Debug.
//
// Observed live 2026-08-18 (audit #1092): a 4-tab AskUserQuestion form with
// preview boxes stored 4001 runes with a leading marker and only 3 of its 4
// "[question N/4]" heads surviving. The real 3-tab preview fixture in
// internal/domain/testdata measures 3606 runes, so 4000 does not fit even four
// tabs — every large form hits this, not an edge case.
//
// 12000 fits six to eight preview tabs. It is deliberately a bound rather than
// "no limit": PruneAuditExcerpts excludes 'escalated'/'auto_accepting' at any
// age precisely because this pass reads the column, so a pending form row is
// never reclaimed and the budget sets how much an abandoned queue can cost.
const aggregateMaxRunes = 12000

// excerptBudget picks the storage budget for a capture: an aggregate gets
// aggregateMaxRunes, everything else snapshotMaxRunes.
//
// The gate is a STRICT parse rather than LooksLikeAggregatedMCQ's marker test,
// and the difference matters in exactly one direction. At write time the content
// has not been truncated yet, so a genuine aggregate always parses completely —
// while the marker test would also hand the large budget to any pane on which an
// agent merely PRINTED a "[question 1/4]" line. LooksLikeAggregatedMCQ stays what
// it is: the READER's evidence that an already-stored row is a mangled aggregate.
//
// It tests the CONTENT rather than the Situation because several writers only
// hold the string by the time they store it.
func excerptBudget(content string) int {
	if _, ok := domain.AggregatedMCQFrames(content); ok {
		return aggregateMaxRunes
	}
	return snapshotMaxRunes
}

// truncateExcerpt is truncateTailRunes under the aggregate-aware budget. Every
// writer of an audit row's pane_excerpt goes through it, so a stored row and a
// freshly captured one are always cut the same way — which duplicatePendingEscalation
// depends on for its exact-match compare.
func truncateExcerpt(s string) string {
	return truncateTailRunes(s, excerptBudget(s))
}

// maxReviewOutput caps the accepted action-review replacement text (matches
// the LLM adapter's 16KB capture cap): the result is typed into a pane, so
// runaway output degrades to the fallback instead of being trimmed.
const maxReviewOutput = 16 * 1024

// decideAndAct is the decision tail shared by handleTransition and the
// multi-tab sweep outcome: signature, state reads, safety inputs, the pure
// decision core, and dispatch.
func (d *Daemon) decideAndAct(ctx context.Context, situation domain.Situation,
	tr domain.AgentTransition, agentName string, now time.Time) {

	cfg, _, _ := d.snapshot()

	sig := domain.ComputeSignatureN(situation, cfg.Embedding.PaneSalientChars)
	// Semantic resolution may remap the key onto an existing learned
	// signature (embedding / BM25 match on the masked salient content);
	// sig.Raw always keeps the literal content hash.
	//
	// With llm.reranking_command set it may also come back PROVISIONAL: a
	// non-nil plan means an LLM judge has to choose among the candidates
	// cosine admitted, and that is a subprocess this loop cannot wait on. The
	// decision then resumes in handleRerankOutcome, which re-enters
	// decideAndActResolved with the judged key. The returned sig is what the
	// ordinary cosine pass would have chosen, so a judge that cannot be
	// started costs nothing — startRerank reporting false means "carry on".
	resolved, ranked, plan := d.resolveSignatureN(ctx, cfg, sig, situation)
	if plan != nil && d.startRerank(ctx, situation, tr, agentName, resolved, sig, plan) {
		return
	}
	d.decideAndActResolved(ctx, situation, tr, agentName, now, resolved, ranked)
}

// walkRankedDecision tries the judge's ranked rules in order and returns the
// first (signature, decision) pair that resolves without escalating, or the
// head's pair when none does.
//
// head/headDecision are already computed by the caller, so a list of one — every
// non-rerank situation — costs nothing and takes no extra store read.
//
// The DecideInput is passed by pointer and its Signature/State/History are
// rewritten per candidate. Everything else in it is per-SITUATION or per-AGENT
// and identical across candidates, which is precisely why the walk cannot loosen
// a safety control: the kill switch, the never-auto match, the suspected-
// irreversible heuristic and the rate guard veto every candidate or none.
//
// A state read that FAILS drops that candidate rather than failing the walk —
// the head's escalation is still available, and turning a transient store error
// into a lost decision would be worse than trying one fewer alternative.
func (d *Daemon) walkRankedDecision(ctx context.Context, s domain.Situation,
	head domain.SignatureResult, headDecision domain.Decision,
	ranked []domain.SignatureResult, in *domain.DecideInput,
) (domain.SignatureResult, domain.Decision) {

	if headDecision.Action != domain.ActionEscalate || len(ranked) < 2 {
		return head, headDecision
	}
	for i, alt := range ranked {
		if i == 0 || alt.Signature == head.Signature {
			continue // the head is what headDecision already answers
		}
		state, history, rate, retries, killActive, err := d.readDecisionState(ctx, alt, s)
		if err != nil {
			slog.Warn("re-ranking fallback: state read failed; skipping this alternative",
				"signature", alt.Signature, "error", err)
			continue
		}
		in.Signature, in.State, in.History = alt, state, history
		in.Rate, in.RetryCount, in.KillActive = rate, retries, killActive
		dec := domain.Decide(*in)
		if dec.Action == domain.ActionEscalate {
			slog.Debug("re-ranking fallback: alternative also escalates",
				"signature", alt.Signature, "rank", i+1, "reason", dec.Reason)
			continue
		}
		// INFO: the operator's only signal that the answer came from a rule
		// the judge ranked BELOW its best match, which is worth being able to
		// see when auditing why a screen was answered the way it was.
		slog.Info("re-ranking fallback: the best match could not act; using a lower-ranked rule",
			"agent", s.AgentID, "signature", alt.Signature, "rank", i+1,
			"relevance", alt.Match.Score, "best", head.Signature,
			"best_refused", headDecision.Reason)
		dec.Rationale = fmt.Sprintf("%s; re-ranking fell back to the judge's #%d of %d (best match %s could not act: %s)",
			dec.Rationale, i+1, len(ranked), shortSignature(head.Signature), headDecision.Reason)
		return alt, dec
	}
	// Nothing below the head could act either, so the head escalates: it is the
	// judge's best match and the rule the operator should be asked about.
	return head, headDecision
}

// shortSignature trims a signature to its type prefix and a few hex digits, for
// a log line or a rationale that must stay readable.
func shortSignature(sig string) string {
	if i := strings.IndexByte(sig, ':'); i >= 0 && len(sig) > i+9 {
		return sig[:i+9]
	}
	return sig
}

// saveSignatureProvenance records the pane snapshot a learning key was FIRST
// seen with (insert-or-ignore; an in-memory cache skips the no-op write on
// repeat sightings), so the Rules views can show what situation a learned
// action answers. Best-effort — never blocks the decision.
func (d *Daemon) saveSignatureProvenance(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, now time.Time) {

	if sig.Signature == "" {
		return
	}
	d.mu.Lock()
	saved := d.snapshotSaved[sig.Signature]
	d.mu.Unlock()
	if saved {
		return
	}
	// Deliberately NOT truncateExcerpt: a signature snapshot is provenance for
	// `hap signatures show` (which prints it unpaged), not the Guard 3
	// comparison input, and signature_snapshots has no retention path at all —
	// one row per learned signature, forever. The aggregate budget is for the
	// column auto-accept reads.
	if err := d.opt.Store.SaveSignatureSnapshot(ctx, sig.Signature,
		truncateTailRunes(s.Content, snapshotMaxRunes), now); err != nil {
		slog.Warn("signature snapshot write failed", "error", err)
		return
	}
	d.mu.Lock()
	d.snapshotSaved[sig.Signature] = true
	d.mu.Unlock()
}

// decideAndActResolved is decideAndAct once the learning key is FINAL: rule
// provenance, state reads, safety inputs, the pure decision core, and dispatch.
//
// It is a separate entry point because an LLM-as-a-judge re-rank suspends the
// pipeline between the two halves — everything above needs only the situation,
// everything below is keyed on the RESOLVED signature (the provenance snapshot
// first of all), so the split falls exactly where the deferral does.
func (d *Daemon) decideAndActResolved(ctx context.Context, situation domain.Situation,
	tr domain.AgentTransition, agentName string, now time.Time, sig domain.SignatureResult,
	ranked []domain.SignatureResult) {

	cfg, allow, _ := d.snapshot()

	// Assemble decision inputs (all reads). ranked carries the judge's ordered
	// answer when one applied; the walk below re-reads state per candidate, so
	// this first read is the head's.
	state, history, rate, retries, killActive, readErr := d.readDecisionState(ctx, sig, situation)
	if readErr != nil {
		slog.Error("state read failed; escalating", "error", readErr)
		d.escalate(ctx, situation, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonPersistenceFailed,
			Rationale: readErr.Error(),
		}, tr, now)
		return
	}
	disabled, err := d.opt.Store.AgentDisabled(ctx, situation.AgentID)
	if err != nil {
		slog.Error("disabled-state read failed; escalating", "error", err)
		d.escalate(ctx, situation, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonPersistenceFailed,
			Rationale: "disabled-state read: " + err.Error(),
		}, tr, now)
		return
	}

	// Both the never-auto match and the suspected-irreversible heuristic scan
	// only the actionable region (pending dialog + outbound task text), not the
	// full scrollback: a destructive phrase anywhere in stale scrollback (old
	// commands, agent narration *about* destructive operations) must not veto a
	// benign pending action (FR-015/FR-016). A destructive command in the
	// pending dialog itself still matches.
	declared := d.declaredTask(ctx, cfg, tr, agentName)
	declaredPrompt := ""
	if declared != nil {
		declaredPrompt = declared.Prompt()
	}
	scan := domain.IrreversibleScanContent(situation, declaredPrompt)
	allowHit, allowMatched := allow.Match(situation.AgentType, scan)

	var irrevHit domain.IndicatorHit
	suspected := false
	if !allowMatched {
		irrevHit, suspected = allow.SuspectedIrreversible(situation.AgentType, scan)
	}

	// A folder-trust prompt names its folder on screen, but the capture is a
	// consuming delta that can start below that header; the agent's cwd then
	// names it instead.
	paneCwd := ""
	if p, ok := domain.FolderTrustSituation(situation); ok && p.Folder() == "" {
		paneCwd = d.knownCwd(ctx, situation)
	}

	// NOTE: the LLM review of a declared task deliberately does NOT fork here.
	// It used to, and that placement is what forced it to be mutually exclusive
	// with enable_auto_send_task_when_idle (issue #255): preempting Decide meant
	// a signature graduated to autonomous on @next_task:declared could never
	// act, and the review's only failure mode was an escalation — which at the
	// time barred an agent from the idle poll entirely, silently switching
	// auto-send off. (That gate is gone; the review still never escalates.)
	//
	// The review is now a pre-DELIVERY filter (tasklistreview.go): Decide runs
	// normally and decides THAT a task goes, then deliverDeclared hands the
	// resolved task to the LLM, which revises the list and picks which task
	// actually ships. It never escalates.
	in := domain.DecideInput{
		Situation:            situation,
		Signature:            sig,
		State:                state,
		History:              history,
		ConfidenceThresholds: confidenceThresholds(cfg),
		ConfirmationWeight:   cfg.Learning.ConfirmationWeight,
		Decay:                confidenceDecay(cfg),
		GraduationN:          cfg.Learning.GraduationN,
		KillActive:           killActive,
		Rate:                 rate,
		RateLimits: domain.RateLimits{
			MaxConsecutive: cfg.Limits.MaxConsecutiveAutoPrompts,
			MaxPerMinute:   cfg.Limits.MaxAutoPromptsPerMinute,
			Inert:          d.limitsInert(ctx, cfg),
		},
		Now:                    now,
		RetryCount:             retries,
		MaxRetries:             cfg.Limits.MaxErrorRetries,
		DeclaredTask:           declared,
		LLMConfigured:          d.llmPort() != nil && d.llmPort().Configured(),
		GenerateTaskConfigured: d.taskGenPort() != nil,
		NeverAutoRuleHit:       allowHit,
		NeverAutoMatched:       allowMatched,
		SuspectedIrreversible:  suspected,
		IrreversibleHit:        irrevHit,
		PaneCwd:                paneCwd,
	}

	decision := domain.Decide(in)

	// The judge's answer is a RANKED list, and hap walks it. The rule it put
	// first may be in shadow mode, below its confidence threshold, or naming an
	// option this screen no longer offers — none of which the judge can see,
	// because only domain.Decide knows a rule's learned state. So an escalating
	// head is not the end of the answer: the next rule the judge affirmed gets
	// the same question, and the first one that resolves autonomously wins.
	//
	// This can never loosen a safety control. Every gate that does not depend on
	// the SIGNATURE — the kill switch, the never-auto match, the suspected-
	// irreversible heuristic, the rate guard — is already fixed in `in` and
	// identical for every candidate, so a decision they veto is vetoed for all
	// of them and the walk lands back on the head. Only the learning-derived
	// refusals vary, which is exactly what the fallback is for.
	//
	// If nothing resolves, the HEAD is what escalates: it is the judge's best
	// match, and it is the rule the operator should be shown and asked about.
	sig, decision = d.walkRankedDecision(ctx, situation, sig, decision, ranked, &in)

	// Rule provenance: keep the pane snapshot the signature was FIRST seen
	// with (insert-or-ignore; an in-memory cache skips the no-op write on
	// repeat sightings), so the Rules views can show what situation a
	// learned action answers. Best-effort — never blocks the decision.
	//
	// It runs AFTER the walk so only the rule actually used gets a snapshot;
	// writing one per candidate would record provenance for rules this
	// situation never acted on.
	d.saveSignatureProvenance(ctx, situation, sig, now)

	if disabled {
		if decision.Action == domain.ActionEscalate {
			d.escalate(ctx, situation, sig, decision, tr, now)
		} else {
			d.auditAgentDisabled(ctx, situation, sig, tr, decision.Input,
				decision.Confidence, nil, "", "", now)
		}
		return
	}

	// Any newer decision for this agent owns the pane: an in-flight action
	// review for a DIFFERENT situation must never deliver behind it. A same-
	// signature send is kept — startActionReview drops it as a duplicate.
	keepSig := ""
	if decision.Action == domain.ActionSend {
		keepSig = sig.Signature
	}
	d.cancelPreDeliveryReviewExcept(ctx, situation.AgentID, keepSig)

	switch decision.Action {
	case domain.ActionSend:
		d.act(ctx, situation, sig, decision, tr, declared, now)
	case domain.ActionKindNoop:
		d.deliverNoop(ctx, situation, sig, decision, tr, now)
	case domain.ActionConsult:
		d.consultLLM(ctx, cfg, situation, sig, now)
	case domain.ActionGenerateTask:
		// ActionGenerateTask for an idle situation only fires when there is no
		// REAL pending task, and since the refill path was removed with
		// llm.task_generate_command_start it fires ONLY for ReasonNoTaskSource
		// — which Decide answers only when no source was declared at all. So
		// declared is always nil here; the argument below is threaded through
		// for the dormant exhausted-source branch (see generateTask).
		//
		// But "no declared task" has two very different causes, and only one of
		// them licenses inventing work. A source may own this agent and simply
		// be unreadable right now — a briefly unreachable provider, a bad
		// credential, a snapshot not yet warm after a reload. Generating then
		// would write invented tasks for an agent whose real list is full of
		// pending work, which is the opposite of what the operator asked for.
		// Escalate instead: the operator can see the source is broken.
		//
		// With its OWN reason and the failure itself, never the generate
		// decision as it stands: that one carries no reason and the rationale
		// "generating a task suggestion", so the row used to read as a
		// generation that produced nothing — the opposite of what happened —
		// and nothing on it named the source or why it could not be read.
		if declared == nil {
			if _, _, unusable := d.matchTaskSource(ctx, cfg, tr.AgentID, tr.AgentType,
				tr.WorkspaceID, agentName); unusable != nil {
				slog.Warn("task source is configured but unusable; escalating instead of generating tasks",
					"agent", situation.AgentID, "error", unusable)
				d.escalate(ctx, situation, sig, domain.Decision{Action: domain.ActionEscalate,
					Reason: domain.ReasonTaskSourceUnusable, Confidence: decision.Confidence,
					Rationale: domain.TaskSourceUnusableRationale(unusable)}, tr, now)
				return
			}
		}
		// Dedup BEFORE the LLM runs, not after. handleTaskGenOutcome funnels every
		// outcome back through escalate(), which applies this same verdict before
		// its audit write — so when the answer is "duplicate", the whole generation
		// is dead work, and it is the expensive kind: a full LLM CLI subprocess in
		// the agent's cwd. See duplicateAskBeforeLLM for why equivalence with
		// escalate()'s guard is what makes this safe (and why the obvious weaker
		// justification is wrong). escalate() still re-checks, which covers the
		// async outcome landing after the queue moved on.
		//
		// The read and the ignore are separate operations, so an operator
		// dismissing the matching pending row in between makes this suppress a
		// generation escalate() would by then have allowed. That window is
		// inherent to the check rather than introduced here — escalate() reads
		// the same set and writes the same row non-atomically — and this call
		// site NARROWS it, from "an LLM subprocess plus a write" to just the
		// write. Its cost is also bounded to one skipped cycle: nothing is
		// staged before this point (StageLLMRequest lives inside generateTask),
		// so no request row, reservation or file write is stranded, and the next
		// attention event or idle re-drive raises the situation again. Making it
		// atomic would need a store method fusing the query with the audit write,
		// applied to escalate() too or the two verdicts diverge — a large change
		// against a race whose worst outcome self-heals, and whose trigger
		// (the operator retiring exactly this ask) is the case where skipping is
		// arguably right anyway.
		if d.duplicateAskBeforeLLM(ctx, situation) {
			// Mirror escalate()'s own first act: this episode is resolving without
			// an autonomous send, so an auto-send pairing held for this agent is
			// spent and must not be withheld from the rest of the herd.
			d.dropAutoTaskClaim(situation.AgentID)
			d.ignoreDuplicate(ctx, situation, tr, now)
			return
		}
		// And the queue-notice guards, for the same reason and at the same
		// position: escalate() applies this identical verdict before its audit
		// write, so a notice suppressed there is one this generation could never
		// have delivered — but only AFTER the LLM subprocess has run in the
		// agent's cwd. On an install with llm.task_generate_command configured
		// that subprocess is where the whole cost of the #526 flood sits: 454
		// no_task_source rows means 454 generations, every one of them for a row
		// that was then dismissed by hand.
		//
		// The reason is ReasonNoTaskSource by construction here (see the comment
		// at the top of this arm), and it is asked for explicitly rather than
		// taken from the decision, which carries none.
		//
		// Same bound as duplicateAskBeforeLLM's: nothing is staged before this
		// point — StageLLMRequest lives inside generateTask — so no request row,
		// reservation or file write is stranded, and the next attention event
		// raises the situation again once the guard clears.
		if d.queueNoticeWithheld(ctx, situation, domain.ReasonNoTaskSource, now) {
			d.dropAutoTaskClaim(situation.AgentID)
			return
		}
		d.generateTask(ctx, cfg, situation, sig, tr, now, declared != nil)
	default:
		d.escalate(ctx, situation, sig, decision, tr, now)
	}
}

// truncateRunes shortens s to at most n runes, marking the cut with an
// ellipsis (rune-safe: never splits a UTF-8 sequence).
func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// truncateTailRunes shortens shell/CLI context to its final n runes. The
// actionable prompt or error is normally at the bottom, so stored situation
// snapshots must discard old scrollback from the top rather than the result.
func truncateTailRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return excerptTruncationMarker + string(runes[len(runes)-n:])
}

// cancelPreDeliveryReviewExcept invalidates the agent's in-flight action review
// unless it is for keepSig. The cancelled flight's outcome is dropped by the
// token check; its staged llm_requests row is expired best-effort so it does
// not block other consults for this agent until expireStaleLLMWork.
func (d *Daemon) cancelPreDeliveryReviewExcept(ctx context.Context, agentID, keepSig string) {
	d.mu.Lock()
	fl, ok := d.preDeliveryReviewInFlight[agentID]
	if !ok || (keepSig != "" && fl.signature == keepSig) {
		d.mu.Unlock()
		return
	}
	delete(d.preDeliveryReviewInFlight, agentID)
	d.mu.Unlock()
	fl.cancel()
	if err := d.opt.Store.UpdateLLMRequestStatus(ctx, fl.requestID, "expired"); err != nil {
		slog.Error("expiring superseded action-review request failed",
			"request", fl.requestID, "error", err)
	}
	slog.Info("in-flight action review superseded", "agent", agentID)
}

// readDecisionState gathers all store reads for one decision. The latest
// kill event is read on every tick so a kill takes effect even before any
// reload nudge arrives (FR-017).
func (d *Daemon) readDecisionState(ctx context.Context, sig domain.SignatureResult, s domain.Situation) (
	state *domain.SignatureState, history []domain.DecisionRecord, rate domain.AgentRate, retries int, killActive bool, err error,
) {
	kill, err := d.opt.Store.LatestKillEvent(ctx)
	if err != nil {
		return nil, nil, rate, 0, true, err // fail closed: treat as killed
	}
	killActive = domain.KillStateActive(kill)

	if sig.Signature != "" {
		if state, err = d.opt.Store.GetSignature(ctx, sig.Signature); err != nil {
			return nil, nil, rate, 0, killActive, err
		}
		if history, err = d.opt.Store.DecisionsForSignature(ctx, sig.Signature, 50); err != nil {
			return nil, nil, rate, 0, killActive, err
		}
	}
	r, err := d.opt.Store.GetAgentRate(ctx, s.AgentID)
	if err != nil {
		return nil, nil, rate, 0, killActive, err
	}
	rate = *r
	if s.Type == domain.SituationError && sig.Signature != "" {
		er, err := d.opt.Store.GetErrorRetry(ctx, sig.Signature)
		if err != nil {
			return nil, nil, rate, 0, killActive, err
		}
		retries = er.RetryCount
	}
	return state, history, rate, retries, killActive, nil
}

// isDeclaredTaskPrompt reports whether the text about to be delivered IS the
// resolved checklist item's rendered prompt, rather than a learned reply that
// happens to be going to an agent a task source also matches.
//
// The comparison is exact because Decide puts declared.Prompt() into dec.Input
// verbatim for a declared-task decision — it is the same rendering, not a
// paraphrase of it.
//
// It has TWO callers in act and they must agree: one decides that the ACTION
// rules do not judge this text, the other that the delivery carries the task
// (and so reserves the item and may go through the pre-delivery review). A
// second copy of the expression that drifted would leave a hand-out screened as
// though it were an answer, or an answer treated as though it were a task.
func isDeclaredTaskPrompt(declared *domain.DeclaredTask, input string) bool {
	return declared != nil && declared.Task != domain.NoTaskContent &&
		declared.Prompt() == input
}

// act performs a confirmed autonomous action with the pre-action audit
// guard: the audit record must be durably committed BEFORE any input is
// sent; a persistence failure blocks the action and notifies (FR-024).
// declared is the task source resolved for this situation (nil when none
// matched); it rides along so a send that IS the declared task can reserve the
// item as it goes — see reserveDeclaredTask.
func (d *Daemon) act(ctx context.Context, s domain.Situation, sig domain.SignatureResult,
	dec domain.Decision, tr domain.AgentTransition, declared *domain.DeclaredTask, now time.Time) {

	// The never-auto patterns also screen the OUTBOUND text: a next-task
	// line from a task file (or any learned action) naming an irreversible
	// operation must never be delivered automatically (FR-015).
	cfg, allow, _ := d.snapshot()
	// A folder-trust prompt is the operator's alone (ReasonFolderTrust).
	// domain.Decide already refuses it; this is the last word for any path that
	// reaches act with one standing, ahead of every keystroke route below —
	// agy's keyed deliverer included.
	if p, ok := domain.FolderTrustSituation(s); ok {
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonFolderTrust,
			Rationale: p.Summary(""), Confidence: dec.Confidence,
		}, tr, now)
		return
	}
	if hit, matched := allow.Match(s.AgentType, dec.Input); matched {
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonNeverAutoMatch,
			Rationale:  "outbound: " + hit.Diagnostic(),
			Confidence: dec.Confidence,
		}, tr, now)
		return
	}
	// The ACTION rules screen the chosen ANSWER — never a task hand-out. They
	// name menu options that must never be picked ("and always allow",
	// "Persist to settings.json"), and a checklist item is prose describing work
	// to do: matching them against it refuses the work for containing a phrase,
	// which actionRefused's own doc comment rules out and which the auto-accept
	// copy of this screen already exempts.
	//
	// It is latent only until an operator writes one rule — which is precisely
	// what the never-auto action feature invites — and then deterministic: a
	// task reading "allow all origins in dev" escalates every time, for a reason
	// (never_auto_match) that is in autoAcceptExcludedReasons, so it is
	// permanently operator-only.
	//
	// The discriminator here is stronger than the auto-accept path's, because
	// this site HOLDS the resolved task: there, the only evidence is that
	// MaterializeForSend expanded a sentinel into prose, so it infers the case
	// from outbound differing from the suggestion; here the rendered prompt can
	// be compared directly. Same question, better answer — do not replace this
	// with the inequality.
	//
	// What stays is the whole never-auto SITUATION screen above: FR-015 says a
	// next-task line naming an irreversible operation must never be delivered
	// automatically, and that is the gate saying so.
	if !isDeclaredTaskPrompt(declared, dec.Input) {
		if why := d.actionRefused(s.AgentType, dec.Input); why != "" {
			d.escalate(ctx, s, sig, domain.Decision{
				Action: domain.ActionEscalate, Reason: domain.ReasonNeverAutoMatch,
				Rationale:  "outbound action: " + why,
				Confidence: dec.Confidence,
			}, tr, now)
			return
		}
	}

	// Multi-tab MCQ forms are answered with a digit series, one keystroke
	// per tab — never a single mapped label, never rewritten.
	if s.Type == domain.SituationChoice && s.EffectiveAnswerCount() > 1 {
		d.deliverSeries(ctx, s, sig, dec, tr, now)
		return
	}

	// Claude's "Select remote environment" picker commits per a per-build
	// protocol (the digit may only move the caret), so answer it adaptively
	// via verified keystrokes. Without the keystroke capability this FAILS
	// CLOSED to escalation: the plain text send below would type the literal
	// label + Enter, and under the caret binding Enter commits whatever
	// option the caret rests on — a rule learned on another project's
	// environment list must never launch the wrong cloud environment.
	if s.Type == domain.SituationApproval && strings.EqualFold(s.AgentType, "claude") {
		if _, isRemoteEnv := domain.ClaudeRemoteEnvForm(s.Content); isRemoteEnv {
			ks, ok := d.opt.Herdr.(ports.KeystrokeSender)
			if !ok {
				d.escalate(ctx, s, sig, domain.Decision{
					Action: domain.ActionEscalate, Reason: domain.ReasonHerdrUnreachable,
					Rationale:  "keystrokes unavailable; the remote-environment picker needs verified keystrokes",
					Confidence: dec.Confidence, Suggestion: "respond: " + dec.Input,
				}, tr, now)
				return
			}
			d.deliverRemoteEnv(ctx, ks, s, sig, dec, tr, now)
			return
		}
	}

	// agy's approvals and questions take KEYS — the digit alone commits — so the
	// send below (digit, then Enter) would answer agy's NEXT screen too. They go
	// to the verified keystroke deliverer, ahead of the action-review rewrite
	// (a form's answer is an offered option, never adapted text). Without the
	// keystroke capability this fails closed to escalation.
	if domain.AgyFormSituation(s.Type, s.AgentType) {
		ks, ok := d.opt.Herdr.(ports.KeystrokeSender)
		if !ok {
			d.escalate(ctx, s, sig, domain.Decision{
				Action: domain.ActionEscalate, Reason: domain.ReasonHerdrUnreachable,
				Rationale:  "keystrokes unavailable; agy forms need verified keystrokes",
				Confidence: dec.Confidence, Suggestion: "respond: " + dec.Input,
			}, tr, now)
			return
		}
		// Refused before an audit row claims an automatic answer: a label the
		// captured form does not offer (a rule learned on another render), or
		// a question's free-text Write-in row. The deliverer re-checks both
		// against the live pane.
		if form, ok := domain.ParseAgyForm(s.Content); ok {
			if _, err := domain.AgyAnswerKey(form, dec.Input); err != nil {
				d.escalate(ctx, s, sig, domain.Decision{
					Action: domain.ActionEscalate, Reason: agyAnswerRefusalReason(err),
					Rationale: err.Error(), Confidence: dec.Confidence,
				}, tr, now)
				return
			}
		}
		d.deliverAgyForm(ctx, ks, s, sig, dec, tr, now)
		return
	}

	// Numbered menus (Claude approvals/choices) accept the option's digit,
	// not the label text; deliver the keystroke the menu expects. Free-text
	// situations deliver the literal reply. s.Content is the classification
	// snapshot, which carries the menu for the situation being acted on.
	outbound, menuMapped := domain.DeliverOutbound(s.Type, s.AgentType, s.Content, dec.Input)

	// Literal free text can be adapted to the live pane by the consult LLM
	// (llm.enable_rewrite_action); menu digits must reach the menu
	// untouched, and a declared task from a [[task_sources]] is never
	// reviewed here — the source's enable_llm_review_before_auto_send gate owns
	// that (an opted-out or LLM-less source delivers its tasks verbatim). The send
	// completes asynchronously via handleActionReviewOutcome, so the learned
	// action is pinned NOW — situation state may drift before delivery.
	//
	// This deliberately runs BEFORE the unmatched-menu gate below: adapting a
	// drifted label to what the pane now offers is exactly what the rewrite is
	// for, and gating first would take every menu situation away from it. The
	// rewritten text is re-checked against the live pane in
	// handleActionReviewOutcome, so nothing skips the gate by going this way.
	if cfg.LLM.EnableRewriteAction && !menuMapped && dec.Input != "" &&
		d.llmPort() != nil && d.llmPort().Configured() {
		if learned := d.learnedAction(ctx, s, dec); learned != domain.ActionNextDeclaredTask {
			d.startActionReview(ctx, s, sig, dec, tr, learned)
			return
		}
	}

	// A learned reply that matches NO option on the menu it is meant to answer
	// is escalated, never sent. The send below would type the label literally,
	// and on a standing menu the agent ignores the letters while the trailing
	// Enter commits whatever option the caret rests on — the first one. That
	// made a drifted or paraphrased rule answer plain "Yes" silently, with a
	// success exit code (verified live 2026-07-31 against Claude Code 2.1.220,
	// whose approval renders "don’t" with U+2019 where every learned rule writes
	// the ASCII "don't"). Choice situations already refuse this in
	// domain.Decide's option-set check; approvals had no equivalent, so this is
	// the one gate covering both.
	//
	// No Suggestion is offered, matching the never-auto escalation above: this
	// reply is un-confirmable by construction — the operator confirming it would
	// land in deliver.Deliver and be refused there for the very same reason.
	if domain.UnmatchedMenuReply(s.Type, s.AgentType, s.Content, dec.Input) {
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonUnfamiliarOptions,
			Rationale:  "learned reply matches none of the offered options: " + dec.Input,
			Confidence: dec.Confidence,
		}, tr, now)
		return
	}

	// Mark this delivery as THE declared task only when it really is one — a
	// learned free-text reply for the same agent must not consume a task or be
	// routed into the task-list review.
	//
	// Deliberately NOT gated on declared.Reserve. Reserving is what an
	// auto-send source does with the item; carrying the declared task is what
	// tells deliverDeclared this send is reviewable, and a source can opt into
	// the review without opting into unattended hand-out. reserveDeclaredTask
	// still no-ops for a non-reserving source, so nothing is marked "[-]" that
	// was not before.
	del := delivery{sendText: outbound, menuDigit: menuMapped, input: dec.Input, rationale: dec.Rationale}
	if isDeclaredTaskPrompt(declared, dec.Input) {
		del.declared, del.taskText = declared, declared.Task
	}

	// A Claude menu digit is pressed under the pane claim (pressClaudeMenu);
	// refuse a busy pane here, before an audit row claims an answer.
	if d.claudeMenuPaneBusy(s.Type, s.AgentType, s.AgentID, menuMapped) {
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonPaneBusy, Rationale: "pane busy",
			Confidence: dec.Confidence, Suggestion: "respond: " + dec.Input,
		}, tr, now)
		return
	}

	// learned stays empty: deliverAutonomous computes it after the send,
	// exactly as the pre-review code did.
	//
	// This is the ONE delivery site that can carry a declared task, so it is
	// the one that routes through deliverDeclared — the pre-delivery task-list
	// review's only entry point. Every other deliverAutonomous caller builds a
	// delivery with no declared task by construction (see deliverDeclared).
	d.deliverDeclared(ctx, s, sig, dec, tr, del, now)
}

// learnedAction is the action recorded in decision history for a rule-path
// send (idle learns symbolically so signatures generalize across tasks).
func (d *Daemon) learnedAction(ctx context.Context, s domain.Situation, dec domain.Decision) string {
	switch {
	case dec.OptionID != "":
		return dec.OptionID
	case s.Type == domain.SituationIdle:
		if d.declaredTaskFor(ctx, s) != nil {
			return domain.ActionNextDeclaredTask
		}
		return domain.ActionNextInferredTask
	}
	return dec.Input
}

// llmLearnedAction is the action recorded in decision history for an LLM
// decision — the counterpart of learnedAction on the consult path.
//
// An ordinary consult (approval / choice / error, and an idle consult with no
// task source, where the LLM authors free text) learns llmDec.Action — which is
// exactly what gets delivered. Deliberately NOT llmDec.OptionID, even though
// learnedAction prefers dec.OptionID: that one comes from domain.Decide and
// agrees with the send by construction, whereas llmDec.OptionID is supplied by
// the model and can survive unresolved on the legacy option_id alias, which
// would learn an answer the daemon never sent.
//
// A declared-task send never lands here: it goes through the pre-delivery task
// review (tasklistreview.go), which learns SYMBOLICALLY — "send the next
// declared task", not the text of one particular task.
func (d *Daemon) llmLearnedAction(llmDec *domain.LLMDecision) string {
	return llmDec.Action
}

// delivery describes one autonomous send: what to write to the pane, what
// to audit, and what to learn.
type delivery struct {
	sendText string // exactly what is written to the pane
	// menuDigit marks sendText as a menu digit mapped from the reply
	// (DeliverOutbound's bool) — for Claude, pressed as a key with a
	// conditional Enter (domain.ClaudeMenuDigit, #564).
	menuDigit bool
	// decided is the screen the reply was decided from, when it is not
	// s.Content — the action review maps its answer on a fresh visible read.
	// A Claude menu digit refuses to press into a different dialog (#571).
	decided   string
	input     string // audit Input and the "auto:" action label
	rationale string
	llmOutput string // LLM review diagnostics, when applicable
	// llmSessionID names the CLI conversation behind llmOutput — the
	// transcript that review left behind. Empty when no LLM was involved.
	llmSessionID string
	learned      string // ChosenAction recorded for learning
	// llmConfidence is the review LLM's self-reported score (0-100) for the
	// audit row; nil when no LLM was involved or none was reported. Recorded
	// for observability only — the action-review path never gates on it.
	llmConfidence *int
	// declared/taskText name the checklist item this send delivers, when the
	// send IS a declared task from a source that reserves (see
	// reserveDeclaredTask). Both empty/nil for every other send.
	declared *domain.DeclaredTask
	taskText string
	// rollback/reservedIndex carry a claim the caller ALREADY took, so
	// deliverAutonomousClaimed reserves nothing and simply honours it. Set only
	// by the pre-delivery task review, which must mutate the list, re-resolve
	// the chosen task and reserve it in ONE critical section — see
	// taskfile.ApplyReview. A nil rollback means "not yet reserved", which is
	// every other path.
	rollback      func()
	reservedIndex int
}

// isIdleTaskHandout reports whether an actual delivery is an unattended
// auto-send-when-idle task hand-out. It keys off the VERIFIED classified
// situation (idle) and the RESOLVED delivery — a reserving declared-task send
// (declared.Reserve, set only for an enable_auto_send_task_when_idle source and
// only when the resolved action was the declared task) — NOT the sweep-time
// tr.AutoIdleSend flag, which is set before the async capture and can go stale
// if the pane turns into an approval by delivery time. Requiring SituationIdle
// keeps this symmetric with the domain admission predicate (decide.go), so a
// non-idle path that somehow carried a reserving task could never escape the
// consecutive counter. Such sends are exempted from the CONSECUTIVE runaway
// counter (see domain.RegisterAutoPromptIdle): they are unattended by design and
// would otherwise pause the source after max_consecutive_auto_prompts tasks. The
// per-minute cap still throttles them.
func isIdleTaskHandout(sit domain.Situation, declared *domain.DeclaredTask) bool {
	return sit.Type == domain.SituationIdle && declared != nil && declared.Reserve
}

// isUnattendedIdleSend reports whether an escalating situation is an
// auto-send-when-idle task hand-out: an idle episode whose matched task source
// reserves its items (enable_auto_send_task_when_idle). Its one caller
// (escalate) uses it to withhold the rate-limit PAUSE from such sends — they are
// unattended by design, and a paused agent is skipped by every future idle sweep
// until a human interacts, so pausing one silently stops the feature.
//
// It keys off the VERIFIED classified situation (s.Type), NOT the sweep-time
// tr.AutoIdleSend flag: that flag is set before the async capture and can go
// stale, so trusting it would let a pane that turned into a real approval since
// the sweep suppress its own rate-limit pause. Gated on the rare rate-limit
// path, so the task-source resolution it does costs nothing on the hot path.
func (d *Daemon) isUnattendedIdleSend(ctx context.Context, s domain.Situation) bool {
	if s.Type != domain.SituationIdle {
		return false
	}
	dt := d.declaredTaskFor(ctx, s)
	return dt != nil && dt.Reserve
}

// advanceAutoPromptRate records one delivered automated prompt against the
// agent's runaway-guard counters. An unattended idle task hand-out advances
// only the per-minute window (RegisterAutoPromptIdle); every other autonomous
// send advances the consecutive counter too. A missing rate row is skipped; an
// update failure only logs (the send already happened — fail-safe daemon path).
func (d *Daemon) advanceAutoPromptRate(ctx context.Context, agentID string, idleHandout bool, now time.Time) {
	rate, err := d.opt.Store.GetAgentRate(ctx, agentID)
	if err != nil {
		return
	}
	var updated domain.AgentRate
	if idleHandout {
		updated = domain.RegisterAutoPromptIdle(*rate, now)
	} else {
		updated = domain.RegisterAutoPrompt(*rate, now)
	}
	updated.AgentID = agentID
	if err := d.opt.Store.UpdateAgentRate(ctx, updated); err != nil {
		slog.Error("agent rate update failed", "error", err)
	}
}

// deliverAutonomous is the shared tail of every autonomous rule-path send:
// pre-action audit guard (FR-024), delivery, and the daemon-owned learning
// and counter writes. It reports whether the input actually reached the
// pane — false covers the lifecycle-barrier refusal, a blocked audit write,
// and a failed send — so callers accounting for an LLM decision's fate
// (handleActionReviewOutcome) never record an undelivered action as applied.
func (d *Daemon) deliverAutonomous(ctx context.Context, s domain.Situation, sig domain.SignatureResult,
	dec domain.Decision, tr domain.AgentTransition, del delivery, now time.Time) bool {
	sent := false
	executed := d.withAgentAutomation(ctx, s, sig, tr, del.input, dec.Confidence, del.llmConfidence, del.llmOutput, del.llmSessionID, now,
		func() { sent = d.deliverAutonomousClaimed(ctx, s, sig, dec, tr, del, now) })
	if !executed && del.rollback != nil {
		// The lifecycle barrier refused (the agent was disabled mid-flight, or
		// the cross-process lock errored) WITHOUT running the closure, so
		// deliverAutonomousClaimed never got to own the caller's claim. Release
		// it here or a task the pre-delivery review already reserved is
		// stranded "[-]" with no task_reservations row — nothing for
		// reclaimStrandedTasks to recover from, so no agent ever picks it up
		// again. Guarded on !executed precisely because that is the one case in
		// which neither abandon() nor the send-failure rollback can have run,
		// so this can never double-release.
		del.rollback()
	}
	if !executed || !sent {
		// Nothing reached the pane — a refused reservation, a rolled-back send,
		// a blocked audit write, or the lifecycle barrier. The pairing must not
		// outlive the attempt: it would keep this agent out of the next sweep
		// AND withhold from every other agent a task that is pending again,
		// until the claim's TTL expired.
		d.dropAutoTaskClaim(s.AgentID)
	}
	return executed && sent
}

// deliverAutonomousClaimed runs while the cross-process per-agent lifecycle
// barrier is held, so SetAgentDisabled cannot commit between audit and send.
// Returns true once the input was sent to the pane (post-send bookkeeping
// failures do not retract that).
func (d *Daemon) deliverAutonomousClaimed(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, dec domain.Decision, tr domain.AgentTransition,
	del delivery, now time.Time) bool {
	// A claim the CALLER already took (the pre-delivery task review, which must
	// reserve inside its own critical section) is owned from here on: this
	// function is the single place that decides whether the send happens, so it
	// is the single place that may undo the claim. Resolved first so every
	// early return below can release it — otherwise a review-reserved item
	// would be stranded "[-]" with no ledger row for the sweep to reclaim from.
	callerRollback := del.rollback
	abandon := func() bool {
		if callerRollback != nil {
			callerRollback()
		}
		d.dropAutoTaskClaim(s.AgentID)
		return false
	}

	// An unattended task hand-out must not land in a pane that has been recycled
	// since capture: the agent it was meant for is gone and a DIFFERENT agent
	// would receive it. Checked before the audit row, because nothing is
	// attempted — the claim is simply released so the next sweep re-pairs.
	if tr.AutoIdleSend || (del.declared != nil && del.declared.Reserve) {
		if recycled, why := d.paneRecycled(ctx, s); recycled {
			slog.Warn("pane was recycled since capture; abandoning the auto-send",
				"agent", s.AgentID, "reason", why)
			return abandon()
		}
	}

	// agy only ever receives typed text at a proven EMPTY composer: herdr reports
	// its modals idle, so a status-gated send could type a hand-out into a
	// standing approval, a picker or the operator's draft. Nothing is attempted —
	// the claim is released and a later capture decides again.
	if domain.IsAgy(s.AgentType) {
		if err := d.agyComposerRefusal(ctx, s.PaneID); err != nil {
			slog.Info("agy composer not ready; not sending", "agent", s.AgentID, "reason", err)
			return abandon()
		}
	}
	// And for every agent type, a human with a draft in the composer, or
	// Claude's folder-trust dialog over it. This is the unattended path by
	// definition, so "the pane is idle" is the only evidence it has that nobody
	// is there — and it is wrong exactly when somebody has started typing and
	// not yet submitted (#526).
	if err := d.replyRefusal(ctx, s.PaneID, s.AgentType, s.Type); err != nil {
		slog.Info("not sending: the composer is not free for typed text",
			"agent", s.AgentID, "reason", err)
		return abandon()
	}

	auditID, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: s.AgentID, AgentType: s.AgentType, Trigger: trigger(tr),
		SituationType: s.Type, Action: domain.AuditActionAutoPrefix + del.input, Input: del.input,
		Confidence: dec.Confidence, LLMConfidence: del.llmConfidence,
		Rationale: del.rationale, LLMOutput: del.llmOutput,
		LLMSessionID: del.llmSessionID,
		Status:       "auto", PaneExcerpt: truncateExcerpt(s.Content), CreatedAt: now,
	}.WithSignatureBaseline(sig))
	if err != nil {
		slog.Error("audit write failed; blocking autonomous action (FR-024)", "error", err)
		d.notify(ctx, "Herd Auto Prompter: persistence failure",
			"An automated action was blocked because its audit record could not be written.")
		return abandon()
	}

	// Claim the checklist item BEFORE the send: marking it after delivery
	// would leave a window in which the very same "[ ]" line is handed to a
	// second idle agent. A refusal here means somebody already took it.
	//
	// A reviewed hand-out arrives ALREADY claimed: the pre-delivery review
	// applies its checklist edits, re-resolves the chosen task and reserves it
	// inside one locked read-modify-write (taskfile.ApplyReview), because a
	// position captured before those edits would address the wrong line
	// afterwards. Re-reserving here would fail — the item is no longer "[ ]" —
	// so the review hands its own claim and rollback down instead.
	rollback, reservedIndex := callerRollback, del.reservedIndex
	if rollback == nil {
		var err error
		rollback, reservedIndex, err = d.reserveDeclaredTask(del.declared, del.taskText)
		if err != nil {
			slog.Warn("declared task could not be reserved; not sending", "agent", s.AgentID, "error", err)
			d.opt.Store.UpdateAuditStatus(ctx, auditID, "escalated")
			d.notify(ctx, "Herd Auto Prompter: action delivery skipped",
				fmt.Sprintf("Agent %s: the next task was claimed or edited before it could be sent (%v); please review the list.", s.AgentID, err))
			return false
		}
	}

	// The LAST look before the keystrokes go out. The proof above was taken
	// before the audit write and the checklist reservation, and each of those is
	// a remote round trip — a Turso commit, or a gist read-modify-write — so
	// seconds can pass in which agy draws an approval menu over the composer that
	// was empty when we looked. agy commits a menu choice on the BARE DIGIT and
	// does not honour bracketed paste at a modal, so a hand-out landing there
	// selects an option and spills its remainder into the composer: observed live
	// 2026-09-12, where the hand-out boilerplate's "index 2" took the
	// conversation-wide "always allow" row. Option 3 on that same menu writes
	// settings.json, so nothing here may be sent on a stale proof. Same shape as
	// claimBlockedBy's last look before an auto-accept claim.
	if domain.IsAgy(s.AgentType) {
		if err := d.agyComposerRefusal(ctx, s.PaneID); err != nil {
			slog.Info("agy's composer stopped being ready between the proof and the send; nothing was typed",
				"agent", s.AgentID, "reason", err)
			rollback()
			// Nothing reached the pane, so this is not a delivery failure and the
			// operator is not notified: the row is retired and a later sweep
			// decides again. The claim is released by deliverAutonomous on !sent.
			d.opt.Store.UpdateAuditStatus(ctx, auditID, domain.AuditStatusIgnored)
			return false
		}
	}
	// The same last look for a human, and it needs one for the same reason: the
	// earlier proof is seconds old, and starting to type is exactly the thing an
	// operator does in those seconds.
	if err := d.replyRefusal(ctx, s.PaneID, s.AgentType, s.Type); err != nil {
		slog.Info("the composer stopped being free between the proof and the send; nothing was typed",
			"agent", s.AgentID, "reason", err)
		rollback()
		d.opt.Store.UpdateAuditStatus(ctx, auditID, domain.AuditStatusIgnored)
		return false
	}

	decided := del.decided
	if decided == "" {
		decided = s.Content
	}
	press, err := d.sendReply(ctx, s, del.menuDigit, decided, del.sendText)
	if isClaudeMenuMoved(err) {
		rollback()
		d.claudeMenuMoved(ctx, s, tr, auditID)
		return false
	}
	if err != nil {
		slog.Error("agent send failed; escalating", "pane", s.PaneID, "error", err)
		// A failed send leaves NO reservation behind — the ledger row below is
		// written only once herdr accepts the keystrokes — so the reclaim
		// sweep's maxTaskHandouts ceiling can never see this item, and nothing
		// would stop the next poll re-offering it to the same unwritable pane,
		// once a minute, forever. Counting the attempt here is what closes that
		// loop: below the ceiling the item returns to "[ ]" so ANOTHER agent can
		// take it, and at the ceiling it stays "[-]" and the operator is asked,
		// exactly as escalateNeverStartedTask leaves a hand-out that landed but
		// was never taken up.
		capped := false
		if reservedIndex > 0 && del.declared != nil {
			attempts, err := d.opt.Store.RecordTaskHandoutAttempt(ctx,
				canonicalTaskPath(del.declared.Locator), del.taskText, now)
			switch {
			case err != nil:
				// Uncounted: roll back and let it be re-offered. Losing the
				// bound is better than stranding a task on a write error.
				slog.Error("auto-send: failed hand-out could not be counted; this item may be re-offered without bound",
					"agent", s.AgentID, "task", del.taskText, "error", err)
			case attempts >= maxTaskHandouts:
				// Only skip the rollback once the operator has actually been
				// told; an unrecorded escalation would leave the item "[-]"
				// with nothing to explain it and no sweep able to reach it.
				capped = d.escalateUndeliverableTask(ctx, s, del, attempts, now)
			}
		}
		if !capped {
			rollback()
		}
		// The claim is released by deliverAutonomous on !sent, for both branches.
		d.opt.Store.UpdateAuditStatus(ctx, auditID, "escalated")
		d.notify(ctx, "Herd Auto Prompter: action delivery failed",
			fmt.Sprintf("Agent %s: could not deliver the decided input; please review.", s.AgentID))
		return false
	}

	d.mu.Lock()
	d.lastAutoSend[s.AgentID] = now
	d.mu.Unlock()
	// Something reached the pane, so this agent's episodes are resolving — give
	// the idle poll its full re-drive budget back (see Daemon.pollRedrive).
	d.clearRedrive(s.AgentID)

	// The keystrokes are out, but herdr accepting them is not proof the agent
	// acted on them. Record the hand-out so the idle sweep can decide from what
	// happens NEXT — the agent going "working" confirms it; the agent parking
	// again without ever doing so returns the item to "[ ]" for a fresh attempt
	// (reclaimStrandedTasks). Recorded AFTER the send, so the failed-send path
	// above — which rolls the item back itself — never leaves a row behind.
	//
	// agy is the one agent that can accept the keystrokes and still not start:
	// it QUEUES text typed during a turn in its composer. Reading the composer
	// back is what tells that apart from a turn that began, and a queued item
	// must NOT get a ledger row — reclaimStrandedTasks would return it to "[ ]"
	// while the queued copy is still on its way to this same agent, and that
	// double send cannot be called back (herdr rejects C-u, so nothing can clear
	// an agy composer). It stays "[-]" and the operator is asked instead.
	//
	// That read-back has to WAIT for agy to repaint and so cannot happen here —
	// verifyAgyHandout owns both outcomes off the loop.
	switch {
	case reservedIndex > 0 && domain.IsAgy(s.AgentType):
		d.verifyAgyHandout(ctx, s, del, auditID, reservedIndex, now)
	case reservedIndex > 0:
		d.recordHandoutReservation(ctx, s, del, auditID, reservedIndex, now)
	}

	// Learning + counters (daemon-owned hot-path rows). The action-review
	// path pins the learned action at decision time; the synchronous path
	// resolves it here, after the send, as it always has.
	learned := del.learned
	if learned == "" {
		learned = d.learnedAction(ctx, s, dec)
	}
	if _, err := d.opt.Store.RecordDecision(ctx, domain.DecisionRecord{
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		ChosenAction: learned, Source: dec.Source, Confidence: dec.Confidence, CreatedAt: now,
	}); err != nil {
		slog.Error("decision record write failed", "error", err)
	}

	d.advanceAutoPromptRate(ctx, s.AgentID, isIdleTaskHandout(s, del.declared), now)

	if s.Type == domain.SituationError {
		er, err := d.opt.Store.GetErrorRetry(ctx, sig.Signature)
		if err != nil {
			slog.Error("error retry read failed; ceiling may undercount", "error", err)
		} else if err := d.opt.Store.UpsertErrorRetry(ctx, domain.ErrorRetry{
			ErrorSignature: sig.Signature, AgentID: s.AgentID,
			RetryCount: er.RetryCount + 1, UpdatedAt: now,
		}); err != nil {
			slog.Error("error retry update failed", "error", err)
		}
	}

	slog.Info("automated action delivered",
		"agent", s.AgentID, "situation", s.Type, "confidence", dec.Confidence,
		"rationale", del.rationale, "audit_id", auditID)

	d.armAfterSend(press, s, auditID, verifyunblock.Params{
		PaneID: s.PaneID, AgentID: s.AgentID, AgentType: s.AgentType,
		Signature: sig.Signature, Input: del.input, Excerpt: s.Content, SituationType: s.Type,
	})
	return true
}

// scheduleUnblockCheck arms the post-action self-check: after the fixed
// one-second delay it re-queries the agent's status and, if the
// agent is STILL blocked, appends a delivery_failed audit row and notifies the
// operator. It is a no-op when the situation type does not block an agent
// (idle). The check runs in its own guarded goroutine via time.AfterFunc so it
// never stalls the monitor loop.
func (d *Daemon) scheduleUnblockCheck(p verifyunblock.Params) {
	if !verifyunblock.Relevant(p.SituationType) || p.PaneID == "" {
		return
	}
	// Keep the diagnostic row's excerpt the same size as the normal audit rows.
	p.Excerpt = truncateExcerpt(p.Excerpt)
	d.armUnblockCheck(p, 0)
}

// maxUnblockCheckDeferrals bounds how often the self-check waits out a Claude
// menu settle (runClaudeSettle) before it reads anyway. A settle is a few
// hundred milliseconds of pane reads, so this is never reached in practice; it
// only keeps a stuck settle from deferring the check forever.
const maxUnblockCheckDeferrals = 10

// armUnblockCheck schedules one self-check attempt. While a Claude menu digit is
// still settling on this agent — its Enter not yet decided — the attempt is
// pushed back instead: read mid-settle, a caret-only dialog about to be
// committed would be reported as a delivery that did not land. This covers every
// arm site at once (auto-accept's finalize, processCorrections for an operator's
// reply) without reordering any of them.
func (d *Daemon) armUnblockCheck(p verifyunblock.Params, deferrals int) {
	delay := d.verifyUnblockDelay
	if delay <= 0 {
		delay = unblockCheckDelay
	}
	d.afterFunc(delay, func() {
		if deferrals < maxUnblockCheckDeferrals && d.claudeSettlingNow(p.AgentID) {
			d.armUnblockCheck(p, deferrals+1)
			return
		}
		_ = logging.Guard("verify-unblock", func() error {
			// Root the check at shutdownCtx (not context.Background) so daemon
			// teardown cancels an in-flight self-check instead of letting it
			// read a store the caller is about to close.
			ctx, cancel := context.WithTimeout(d.shutdownCtx, 10*time.Second)
			defer cancel()
			// Ahead of Check: a new prompt is not a failed delivery, so it
			// writes no delivery_failed row and raises no notification.
			if d.followUpPromptStanding(ctx, p) {
				return nil
			}
			blocked, _, err := verifyunblock.Check(ctx, d.opt.Herdr, d.opt.Store, p, d.opt.Clock.Now())
			if err != nil {
				slog.Warn("post-action unblock self-check failed", "agent", p.AgentID, "error", err)
				return nil
			}
			if blocked {
				// NOTE: this only checks status == blocked; it cannot tell the
				// original prompt from a NEW one the agent raised after
				// answering. A fast agent that answers and immediately blocks on
				// a follow-up may trip a benign false positive.
				slog.Warn("agent still blocked after delivered action",
					"agent", p.AgentID, "situation", p.SituationType, "input", p.Input)
				d.notify(ctx, "Herd Auto Prompter: agent still blocked after action",
					fmt.Sprintf("Agent %s is still blocked ~%dms after the delivered reply — it may not have landed (or the agent raised a new prompt). See hap audit.", p.AgentID, delay.Milliseconds()))
			}
			return nil
		})
	})
}

// maxFollowUpRecaptures bounds how many in-place Claude prompts the self-check
// will capture for one pane before the agent next goes working. A queue longer
// than this falls back to the ordinary "still blocked" notification rather than
// typing on without end. Far above any batch seen live (parallel subagents
// queue one approval each).
const maxFollowUpRecaptures = 32

// followUpPromptStanding is the self-check's first question: did the answer
// land and Claude draw its NEXT prompt in place? If so it schedules a capture of
// that prompt and reports true.
//
// It exists because nothing else would ever look. Concurrent requesters
// (parallel subagents) queue their tool approvals behind one paged dialog ("1
// of 3"); answering one draws the next while herdr keeps reporting the agent
// blocked, so there is no status event, and reconcileAttention skips a pane
// whose parked episode it already handled. The queue then stands forever —
// observed live under full self-prompting, and reproduced against Claude Code
// 2.1.292 with the agent left blocked for 9+ minutes with nothing captured.
//
// Evidence-gated on purpose: the dialog region of the answered capture and of a
// fresh visible read must DIFFER (domain.ClaudeModalAdvanced). An unchanged
// dialog means the answer did not land, which stays the self-check's failure
// to report — capturing it again would answer the same prompt again. Claude
// only: agy re-captures after every answer itself (recaptureAfterAgyAnswer), and
// no other agent is known to page prompts in place.
func (d *Daemon) followUpPromptStanding(ctx context.Context, p verifyunblock.Params) bool {
	if !strings.EqualFold(strings.TrimSpace(p.AgentType), "claude") {
		return false
	}
	if p.SituationType != domain.SituationApproval && p.SituationType != domain.SituationChoice {
		return false
	}
	// A swept form's aggregate is never compared to a live frame
	// (ClaudeModalAdvanced refuses it); refuse it before any herdr read.
	if domain.LooksLikeAggregatedMCQ(p.Excerpt) {
		return false
	}
	if _, ok := domain.ClaudeModalRegion(p.Excerpt); !ok {
		return false
	}
	// Before anything is looked at: a "working" transition handled on the
	// select loop while this goroutine reads herdr cancels the pane's capture,
	// and must void this one too rather than be outlived by it (the consuming
	// recent read would still hold the answered menu).
	d.mu.Lock()
	gen := d.captureGen[p.PaneID]
	d.mu.Unlock()
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		return false
	}
	var live domain.AgentTransition
	found := false
	for _, a := range agents {
		if a.PaneID == p.PaneID {
			live, found = a, true
			break
		}
	}
	if !found || live.Status != "blocked" {
		return false
	}
	pane, err := d.readVisible(ctx, p.PaneID, d.opt.PaneReadLines)
	if err != nil || !domain.ClaudeModalAdvanced(p.Excerpt, pane) {
		return false
	}
	// Not an operator retry and not an idle-poll hand-out: those intents belonged
	// to the capture that was just answered. shutdownCtx, not ctx: ctx is this
	// check's own deadline and is cancelled the moment it returns, which would
	// drop the capture before its delay elapsed. live.Status is already
	// "blocked" (checked above).
	live.RetryAuditID, live.AutoIdleSend = 0, false
	if live.AgentID == "" {
		live.AgentID = p.AgentID
	}
	if live.AgentType == "" {
		live.AgentType = p.AgentType
	}
	capped := false
	scheduled := d.scheduleCaptureIf(d.shutdownCtx, live, func() bool {
		if d.captureGen[p.PaneID] != gen {
			return false
		}
		if d.followUpRecaptures[p.PaneID] >= maxFollowUpRecaptures {
			capped = true
			return false
		}
		d.followUpRecaptures[p.PaneID]++
		return true
	})
	switch {
	case capped:
		slog.Warn("a Claude prompt queue is longer than the self-check will follow; leaving it for the operator",
			"agent", p.AgentID, "captured", maxFollowUpRecaptures)
		return false
	case !scheduled:
		// The agent moved on while we looked; whatever it parks on next raises
		// its own event. Nothing failed, so nothing is reported either.
		return true
	}
	slog.Info("a new Claude prompt replaced the answered one with no status change; capturing it",
		"agent", p.AgentID, "situation", p.SituationType)
	return true
}

// deliverNoop applies a graduated "do nothing" rule autonomously: audit-first
// (FR-024), then the learning and rate writes — but nothing is sent. The
// runaway counter still advances (D3): a self-flapping agent must not
// consult-and-noop silently forever; the consecutive ceiling eventually
// escalates it to a human. lastAutoSend stays untouched (no send happened);
// lastAutoNoop is stamped instead so a self-resuming flap does not read as
// human interaction and reset that counter.
func (d *Daemon) deliverNoop(ctx context.Context, s domain.Situation, sig domain.SignatureResult,
	dec domain.Decision, tr domain.AgentTransition, now time.Time) {
	// Nothing is sent, so the pairing is spent — release it (see escalate).
	d.dropAutoTaskClaim(s.AgentID)
	d.withAgentAutomation(ctx, s, sig, tr, "", dec.Confidence, nil, "", "", now,
		func() { d.deliverNoopClaimed(ctx, s, sig, dec, tr, now) })
}

func (d *Daemon) deliverNoopClaimed(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, dec domain.Decision, tr domain.AgentTransition, now time.Time) {
	auditID, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: s.AgentID, AgentType: s.AgentType, Trigger: trigger(tr),
		SituationType: s.Type, Action: "noop", Input: "",
		Confidence: dec.Confidence, Rationale: dec.Rationale,
		Status: "auto", PaneExcerpt: truncateExcerpt(s.Content), CreatedAt: now,
	}.WithSignatureBaseline(sig))
	if err != nil {
		slog.Error("audit write failed; blocking autonomous noop (FR-024)", "error", err)
		d.notify(ctx, "Herd Auto Prompter: persistence failure",
			"An automated no-op was blocked because its audit record could not be written.")
		return
	}

	if _, err := d.opt.Store.RecordDecision(ctx, domain.DecisionRecord{
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		ChosenAction: domain.ActionNoop, Source: dec.Source, Confidence: dec.Confidence, CreatedAt: now,
	}); err != nil {
		slog.Error("decision record write failed", "error", err)
	}

	if rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID); err == nil {
		updated := domain.RegisterAutoPrompt(*rate, now)
		updated.AgentID = s.AgentID
		if err := d.opt.Store.UpdateAgentRate(ctx, updated); err != nil {
			slog.Error("agent rate update failed", "error", err)
		}
	}

	d.mu.Lock()
	d.lastAutoNoop[s.AgentID] = now
	d.mu.Unlock()

	slog.Info("learned noop applied: no reply sent",
		"agent", s.AgentID, "situation", s.Type, "confidence", dec.Confidence, "audit_id", auditID)
}

// deliverActionReviewNoop stands the daemon down after the review LLM vetoed
// a send ("@noop"): audit-first (FR-024), then the rate write — nothing is
// sent. Unlike deliverNoop and the consult noop, NO decision is recorded:
// this is a delivery-time contextual veto of an already-learned action, not
// a decision about the signature — recorded @noop rows could win the
// plurality and permanently stand the learned rule down (see the
// llmLearnedAction warning) or trip the variance guard on later consults.
// The runaway counter still advances (D3) and lastAutoNoop is stamped, so
// a review-noop loop eventually escalates instead of spinning silently.
func (d *Daemon) deliverActionReviewNoop(ctx context.Context, res actionReviewOutcome,
	llmConf *int, now time.Time) {
	s := res.situation
	rationale := fmt.Sprintf("%s; llm review declined to send (@noop) (original: %q)",
		res.dec.Rationale, truncateRunes(res.dec.Input, 200))
	if res.decision != nil && strings.TrimSpace(res.decision.Rationale) != "" {
		rationale += "; LLM: " + strings.TrimSpace(res.decision.Rationale)
	}
	// applied flips once the veto's audit row is durably written — an audit
	// failure blocks the stand-down (FR-024), so the decision must not
	// resolve as accepted for it.
	applied := false
	executed := d.withAgentAutomation(ctx, s, res.sig, res.tr, "", res.dec.Confidence, llmConf,
		domain.ActionNoop, res.request.SessionID, now, func() {
			auditID, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
				AgentID: s.AgentID, AgentType: s.AgentType,
				Trigger: trigger(res.tr), SituationType: s.Type, Action: "noop", Input: "",
				Confidence: res.dec.Confidence, LLMConfidence: llmConf,
				Rationale:    rationale,
				LLMOutput:    domain.ActionNoop,
				LLMSessionID: res.request.SessionID,
				Status:       "auto", PaneExcerpt: truncateExcerpt(s.Content),
				CreatedAt: now,
			}.WithSignatureBaseline(res.sig))
			if err != nil {
				slog.Error("audit write failed; blocking review noop (FR-024)", "error", err)
				d.notify(ctx, "Herd Auto Prompter: persistence failure",
					"A review-declined no-op was blocked because its audit record could not be written.")
				return
			}
			applied = true
			if rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID); err == nil {
				updated := domain.RegisterAutoPrompt(*rate, now)
				updated.AgentID = s.AgentID
				if err := d.opt.Store.UpdateAgentRate(ctx, updated); err != nil {
					slog.Error("agent rate update failed", "error", err)
				}
			}
			d.mu.Lock()
			d.lastAutoNoop[s.AgentID] = now
			d.mu.Unlock()
			slog.Info("action-review noop: no reply sent",
				"agent", s.AgentID, "situation", s.Type, "audit_id", auditID)
		})
	if res.decision != nil {
		status := "accepted"
		if !executed || !applied {
			status = "rejected"
		}
		if err := d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, status); err != nil {
			slog.Error("llm decision status update failed", "error", err)
		}
	}
}

// escalate records and surfaces an escalation: no input is sent (FR-018).
// noteEpisodeNoticeRaised records that this agent's parked episode now carries
// an escalation for this latched reason. Called only once the audit row exists —
// see the call site in escalate.
func (d *Daemon) noteEpisodeNoticeRaised(agentID string, reason domain.EscalateReason) {
	d.mu.Lock()
	defer d.mu.Unlock()
	per := d.episodeNoticeRaised[agentID]
	if per == nil {
		per = map[domain.EscalateReason]int{}
		d.episodeNoticeRaised[agentID] = per
	}
	if per[reason] == 0 {
		per[reason] = 1
	}
}

// episodeNoticeSuppressed reports whether this parked episode already raised
// this reason, counting the repeat.
//
// It names itself exactly ONCE per episode, per reason. The screens these exist
// for repaint several times a minute, so a line per suppressed event would
// reproduce the flood in the log; silence is not the alternative (notePending's
// rule — the unlogged auto-accept skips cost a five-round investigation).
func (d *Daemon) episodeNoticeSuppressed(agentID string, reason domain.EscalateReason) bool {
	d.mu.Lock()
	n := d.episodeNoticeRaised[agentID][reason]
	if n == 0 {
		d.mu.Unlock()
		return false
	}
	d.episodeNoticeRaised[agentID][reason] = n + 1
	d.mu.Unlock()
	if n == 1 {
		slog.Info("already raised for this parked episode; ignoring repeats until the agent works again",
			"agent", agentID, "reason", reason)
	}
	return true
}

// queueNoticeCooldown is how long a domain.LatchedPerParkedEpisode notice is
// withheld after one was raised for the same agent and reason.
//
// Deliberately longer than escalationDedupWindow (10m) and than the sweep: this
// bounds how often a notice may interrupt a human, not how long a screen stays
// the same. The remedy it asks for — registering a task source — is an act of
// configuration the operator performs on their own clock, so re-asking sooner
// buys nothing, and #526 measured what re-asking on every event costs.
const queueNoticeCooldown = 30 * time.Minute

// queueNoticeWithheld reports whether a queue notice must be withheld right now,
// naming the cause for the log.
//
// Five guards, broadest first, and they answer different questions:
//
//   - the operator (or their deputy) asked for quiet on this agent
//     (`hap snooze`). An instruction, so it outranks every inference below it,
//     and it is scoped to these reasons ALONE — that scope is the whole point
//     of the switch. `hap disable` silences the agent's approvals too, which is
//     why using it to stop a finished agent's queue notices meant re-enabling
//     the agent by hand when its pane was reused (#526).
//   - the AGENT declared a bounded wait (domain.AgentWait, `hap wait`). Also
//     an instruction rather than an inference, so it sits beside the snooze
//     and above everything below — but it is the agent's word, not the
//     operator's, which is why it is BOUNDED and the snooze is not. Scoped to
//     every reason that reaches here, unlike the two guards below: the
//     argument that narrows those is that their evidence can outlive the work,
//     and a declaration cannot.
//   - the agent is waiting on work IT started (domain.BackgroundWorkRunning).
//     This is the only one that is TRUE EVIDENCE rather than bookkeeping: an
//     agent with its own shells running does not need a task, and herdr cannot
//     say so because it reports the pane as idle either way. It reads the
//     situation's own content, which is the RAW pane (classify.Classify stores
//     it unstripped), so it costs no herdr round trip. Scoped to the same one
//     reason the cooldown is, and for the same argument — see
//     noticeCooldownApplies. An indicator can be long-lived (a dev server, a
//     `tail -f`, a watcher), so applying it to the queue-work notices would
//     withhold the hand-out proposal for as long as that process lives, and
//     the proposal is the only path to that work when
//     enable_auto_send_task_when_idle is off.
//   - one was raised recently (queueNoticeCooldown). This is what survives the
//     idle->working->idle flap a background command's output causes, which is
//     exactly what defeats the episode latch below. It applies to
//     ReasonNoTaskSource ALONE — see noticeCooldownApplies.
//   - one was raised in this parked episode (the latch).
//
// Only reasons domain.LatchedPerParkedEpisode names reach here; every other
// escalation on the same event still reaches the operator untouched.
func (d *Daemon) queueNoticeWithheld(ctx context.Context, s domain.Situation,
	reason domain.EscalateReason, now time.Time) bool {

	// A read error is NOT a snooze: an unreadable switch must not silence the
	// operator's queue, which is the direction every other lifecycle read in
	// this file fails in too.
	if snoozed, err := d.opt.Store.AgentSnoozed(ctx, s.AgentID); err != nil {
		slog.Warn("snooze read failed while raising a queue notice",
			"agent", s.AgentID, "error", err)
	} else if snoozed {
		d.noteNoticeWithheld(s.AgentID, reason, "the agent is snoozed")
		return true
	}
	// The agent's own declaration that it is busy until a deadline (#508).
	// Read like the snooze above it and unlike the inference below: it is an
	// INSTRUCTION, so it outranks both, and it is scoped to every reason that
	// reaches this function rather than to ReasonNoTaskSource alone. The
	// argument that narrows BackgroundWorkRunning does not apply — an
	// indicator can outlive the work that painted it (a dev server, a
	// `tail -f`), which is why withholding the queue-work notices on one would
	// be unbounded, while a declaration expires on its own and the agent is
	// asked again the moment it does.
	//
	// A read error does NOT withhold, for the snooze's reason: an unreadable
	// switch must not silence the operator's queue.
	if wait, err := d.opt.Store.AgentWaitFor(ctx, s.AgentID); err != nil {
		slog.Warn("declared-wait read failed while raising a queue notice",
			"agent", s.AgentID, "error", err)
	} else if wait.Active(now) {
		d.noteNoticeWithheld(s.AgentID, reason,
			"the agent declared a wait, "+wait.Remaining(now).Round(time.Second).String()+" left")
		return true
	}
	if noticeCooldownApplies(reason) &&
		domain.BackgroundWorkRunning(s.AgentType, s.Content) {
		d.noteNoticeWithheld(s.AgentID, reason, "the agent is waiting on background work it started")
		return true
	}
	if noticeCooldownApplies(reason) && d.noticeCooldownActive(s.AgentID, reason, now) {
		d.noteNoticeWithheld(s.AgentID, reason,
			"one was raised within the last "+queueNoticeCooldown.String())
		return true
	}
	return d.episodeNoticeSuppressed(s.AgentID, reason)
}

// noticeCooldownApplies reports whether a reason is bounded by the wall clock and
// by the agent's own background work, as well as by the episode.
//
// ReasonNoTaskSource alone, and the dividing line is the one
// domain.LatchedPerParkedEpisode's original comment drew: its remedy is
// REGISTERING A SOURCE, a rare act of configuration, while the other two ask the
// operator to QUEUE WORK — something they do many times a day.
//
// Putting the other two on a clock is a regression, not a nicety, and the suite
// says so: TestHandoutProposalIsRaisedOncePerParkedEpisode and
// TestExhaustedNoticeIsRaisedOncePerParkedEpisodeEvenAfterDismissal both pin
// "a NEW parked episode must be able to propose again" — the operator reads the
// exhausted notice, adds tasks, the agent works and parks, and the hand-out
// proposal is what delivers them. A cooldown would swallow exactly the row that
// gets the agent working again, which is the failure the per-(agent, reason)
// latch was designed to avoid in the first place.
func noticeCooldownApplies(reason domain.EscalateReason) bool {
	return reason == domain.ReasonNoTaskSource
}

// noticeCooldownActive reports whether this agent and reason are still inside
// the cooldown a previous notice opened.
func (d *Daemon) noticeCooldownActive(agentID string, reason domain.EscalateReason,
	now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.noticeCooldownUntil[agentID][reason]
	return ok && now.Before(until)
}

// noteNoticeCooldown opens the cooldown. Called only once the audit row exists,
// for the same reason the episode latch is: a failed insert must leave the next
// event free to raise the notice.
func (d *Daemon) noteNoticeCooldown(agentID string, reason domain.EscalateReason, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	per := d.noticeCooldownUntil[agentID]
	if per == nil {
		per = map[domain.EscalateReason]time.Time{}
		d.noticeCooldownUntil[agentID] = per
	}
	per[reason] = now.Add(queueNoticeCooldown)
	// A raised notice is new information, so the next suppression of it may
	// speak again whatever its cause.
	delete(d.noticeSuppressionNoted[agentID], reason)
}

// noteNoticeWithheld logs one INFO line per (agent, reason, cause).
//
// Per cause, not per suppression: a changed cause is new information — "it has
// shells running" and "one was raised three minutes ago" are different facts —
// while a line per event would move the flood this fixes into the log.
func (d *Daemon) noteNoticeWithheld(agentID string, reason domain.EscalateReason, cause string) {
	d.mu.Lock()
	per := d.noticeSuppressionNoted[agentID]
	if per == nil {
		per = map[domain.EscalateReason]string{}
		d.noticeSuppressionNoted[agentID] = per
	}
	if per[reason] == cause {
		d.mu.Unlock()
		return
	}
	per[reason] = cause
	d.mu.Unlock()
	slog.Info("queue notice withheld", "agent", agentID, "reason", reason, "cause", cause)
}

func (d *Daemon) escalate(ctx context.Context, s domain.Situation, sig domain.SignatureResult,
	dec domain.Decision, tr domain.AgentTransition, now time.Time) {
	d.escalateWith(ctx, s, sig, dec, tr, now, "")
}

// escalateWith is escalate with an optional FORCED auto-dismissal reason: the
// caller has already established that this situation must be RECORDED but never
// put in front of the operator (see domain.ConsultTargetGone).
//
// It is a parameter on the one chokepoint rather than a sibling that writes its
// own dismissed row, because escalate owns work a twin would silently skip —
// dropping the auto-task claim, the pending-escalation dedup, the
// noop-vs-pending latch and the notify — and a local twin of a shared path is
// the shape that passes every test while losing one of those.
//
// The agent-liveness reason wins when both apply: "this agent is gone" is the
// more fundamental fact about the row, and it is what the existing operator
// surfaces already explain.
func (d *Daemon) escalateWith(ctx context.Context, s domain.Situation, sig domain.SignatureResult,
	dec domain.Decision, tr domain.AgentTransition, now time.Time, forced string) {
	// The episode ended without an autonomous send, so an auto-send pairing for
	// this agent is spent: the operator owns the situation now, and holding the
	// claim would withhold a still-pending task from every other agent until
	// its TTL. The file was never touched, so nothing is stranded.
	d.dropAutoTaskClaim(s.AgentID)
	autoDismissReason := d.escalationAutoDismissReason(ctx, s.AgentID)
	if autoDismissReason == "" {
		autoDismissReason = forced
	}

	// Dedup: if this normalized situation is already awaiting the user in the
	// pending-escalation queue, re-raising it would just be a duplicate ask.
	// Ignore the event (no ops) and record why. Gating here rather than before
	// decideAndAct means only a would-be duplicate ESCALATION is suppressed — a
	// situation that can now auto-answer (e.g. after a kill-switch resume) still
	// acts, and the rate guard / retry ceiling still see every repeated event.
	// escalate() is where almost every escalation is born, so this also caps
	// escalation storms from the async LLM/action-review/taskgen rejection paths.
	// A proven-gone/disabled agent still gets an audit row below, so the
	// automatic dismissal remains visible in history. Do not let an older
	// pending row turn that lifecycle decision into an opaque "duplicate".
	if autoDismissReason == "" && d.duplicatePendingEscalation(ctx, s) {
		d.ignoreDuplicate(ctx, s, tr, now)
		return
	}

	// Queue notices are withheld while the agent is waiting on its own
	// background work, inside the cooldown a previous one opened, or already
	// raised in this parked episode — see queueNoticeWithheld, which explains
	// why all three are needed. The dedup above keys on the pane excerpt, which
	// an agy changes on every repaint, so these reasons need an identity that
	// survives a moving screen (finding 5, episodeNoticeRaised); the cooldown
	// additionally survives the idle->working->idle flap a background command's
	// own output causes, which the episode latch cannot (#526); and
	// task_source_exhausted needs one that survives its own DISMISSAL, since
	// full self-prompting retires it and the queue is then empty again by the
	// next sweep.
	// Scoped to domain.LatchedPerParkedEpisode: every other escalation on the
	// same event still reaches the operator. Below the auto-dismiss guard for the
	// same reason the dedup is — a lifecycle dismissal must stay visible in
	// history — and no audit row is written per repeat, since audit_log is never
	// swept.
	if autoDismissReason == "" && domain.LatchedPerParkedEpisode(dec.Reason) &&
		d.queueNoticeWithheld(ctx, s, dec.Reason, now) {
		return
	}

	// Tag-only when the reason self-explains: the escalation line's budget
	// belongs to the suggestion, not to prose repeating the tag.
	rationale := "[" + string(dec.Reason) + "]"
	if dec.Rationale != "" {
		rationale += " " + dec.Rationale
	}
	rec := domain.AuditRecord{
		AgentID: s.AgentID, AgentType: s.AgentType, Trigger: trigger(tr),
		SituationType: s.Type, Action: domain.AuditActionEscalated, Confidence: dec.Confidence,
		LLMConfidence: dec.LLMConfidence,
		// Names the CLI conversation behind this escalation, and so the
		// transcript it left on disk. Empty on non-LLM escalations.
		LLMSessionID: dec.LLMSessionID,
		Rationale:    rationale,
		Status:       "escalated", Suggestion: dec.Suggestion,
		// The content THIS escalation was classified from — per entry,
		// unlike the signature's first-seen provenance snapshot.
		PaneExcerpt: truncateExcerpt(s.Content),
		// How this situation resolved to its rule (cosine / BM25 / exact) and
		// any embedding failure for this event, so the operator can see WHY
		// the matched rule was chosen. Auto-send rows leave these empty.
		MatchMethod: sig.Match.Method,
		MatchScore:  sig.Match.Score,
		EmbedError:  sig.Match.EmbedError,
		CreatedAt:   now,
		// Signature + the persisted baseline (sig_raw / sig_salient /
		// sig_verdict / sig_salient_chars): plumbing only, sig is already a
		// parameter here and is NOT recomputed.
	}.WithSignatureBaseline(sig)
	if autoDismissReason != "" {
		// Store the would-be escalation directly as dismissed. This is atomic
		// from the front-end's perspective (it can never flash in the pending
		// queue), while Action="escalated" plus Status="dismissed" preserves
		// the same append-only audit shape as an operator dismissal.
		rec.Status = "dismissed"
		rec.Rationale += " [" + autoDismissReason + "]"
		if _, err := d.opt.Store.AppendAudit(ctx, rec); err != nil {
			slog.Error("audit write failed for auto-dismissed escalation", "error", err)
			return
		}
		// The reason field carries WHY; the message must not name one cause,
		// since a forced dismissal here is about the SITUATION being gone
		// rather than the agent being unavailable.
		slog.Info("escalation auto-dismissed",
			"agent", s.AgentID, "situation", s.Type, "reason", autoDismissReason)
		return
	}
	auditID, auditErr := d.opt.Store.AppendAudit(ctx, rec)
	if auditErr != nil {
		slog.Error("audit write failed for escalation", "error", auditErr)
	}
	// Latch AFTER the row exists: a failed insert must leave the next event
	// free to raise the notice, or one store error silences it for the
	// whole parked episode.
	if auditErr == nil && domain.LatchedPerParkedEpisode(dec.Reason) {
		d.noteEpisodeNoticeRaised(s.AgentID, dec.Reason)
		if noticeCooldownApplies(dec.Reason) {
			d.noteNoticeCooldown(s.AgentID, dec.Reason, now)
		}
	}

	// Rate-limit escalations pause the agent until human check-in — EXCEPT an
	// auto-send-when-idle hand-out, which is unattended by design. Pausing one
	// would strand the source until a human interacts (a paused agent is skipped
	// by every future idle sweep, autosendidle.go), silently stopping the feature
	// — the same failure the consecutive-counter exemption avoids, one threshold
	// down at the per-minute cap. The per-minute window self-heals, so deferring
	// to a later sweep is the correct throttle; the send simply retries.
	if dec.Reason == domain.ReasonRateLimited && !d.isUnattendedIdleSend(ctx, s) {
		if rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID); err == nil {
			paused := domain.PauseAgent(*rate)
			paused.AgentID = s.AgentID
			d.opt.Store.UpdateAgentRate(ctx, paused)
		}
	}

	agentLabel := s.AgentID
	if name, err := d.opt.Store.EnsureAgentName(ctx, s.AgentID); err == nil && name != "" {
		agentLabel = fmt.Sprintf("%s (%s)", name, s.AgentID)
	}
	title := fmt.Sprintf("Agent %s needs attention", agentLabel)
	body := fmt.Sprintf("%s situation escalated (%s).", s.Type, dec.Reason)
	if dec.Suggestion != "" {
		body += " Suggestion: " + dec.Suggestion
	}
	res := d.notify(ctx, title, body)
	slog.Info("escalated", escalationLogAttrs(s, dec, res)...)

	// Full self-prompting answers the escalation right here rather than leaving it
	// for the sweep. AFTER the notify on purpose: a delivery failure must
	// never have suppressed the operator's alert. Only when the audit row
	// exists — there is nothing to claim otherwise (the sweep is the catch-up
	// for every path this returns early from).
	if auditErr == nil {
		d.maybeFSPAcceptNow(ctx, auditID, s.AgentID, tr, now)
	}
}

// escalationLogAttrs builds the "escalated" log line's key/value pairs.
//
// Split out as a pure function so the one thing an escalation log could never
// say before — whether the operator was actually interrupted — is directly
// testable. The CLI notification path exits 0 even when herdr paints nothing,
// so the delivery keys are emitted ONLY when herdr reported the outcome; an
// unknown must never be logged as a claim either way.
func escalationLogAttrs(s domain.Situation, dec domain.Decision, res ports.NotifyResult) []any {
	attrs := []any{"agent", s.AgentID, "situation", s.Type,
		"reason", dec.Reason, "suggestion", dec.Suggestion,
		"version", buildinfo.Version}
	if !res.Known {
		return attrs
	}
	attrs = append(attrs, "notified", res.Shown)
	if !res.Shown {
		// Only meaningful when herdr declined: naming a reason next to
		// notified=true would read as a caveat on a delivered toast.
		attrs = append(attrs, "notify_reason", res.Reason)
	}
	return attrs
}

const (
	autoDismissAgentNotLive  = "agent_not_live"
	autoDismissAgentDisabled = "agent_disabled"
)

// escalationAutoDismissReason returns a non-empty audit tag only when Herdr
// authoritatively reports that an escalation's target cannot receive operator
// attention: a successful live-agent snapshot omits it, or reports it disabled.
// List failures are inconclusive and deliberately keep the escalation visible.
func (d *Daemon) escalationAutoDismissReason(ctx context.Context, agentID string) string {
	if disabled, err := d.opt.Store.AgentDisabled(ctx, agentID); err == nil && disabled {
		return autoDismissAgentDisabled
	} else if err != nil {
		slog.Warn("disabled-state read failed while raising escalation",
			"agent", agentID, "error", err)
	}
	if agentID == "" || d.opt.Herdr == nil {
		return ""
	}
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		return ""
	}
	for _, agent := range agents {
		if agent.AgentID != agentID {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(agent.Status), "disabled") {
			return autoDismissAgentDisabled
		}
		return ""
	}
	return autoDismissAgentNotLive
}

// auditAgentDisabled records the autonomous action that would have happened,
// without sending, learning, or advancing the rate counter. The exact
// rationale tag is intentionally stable for audit consumers.
func (d *Daemon) auditAgentDisabled(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, tr domain.AgentTransition, input string,
	confidence float64, llmConfidence *int, llmOutput, llmSessionID string, now time.Time) {
	d.audit(ctx, domain.AuditRecord{
		AgentID: s.AgentID, AgentType: s.AgentType, Signature: sig.Signature,
		Trigger: trigger(tr), SituationType: s.Type,
		Action: domain.AuditActionDenied, Input: input, Confidence: confidence,
		LLMConfidence: llmConfidence, LLMOutput: llmOutput,
		LLMSessionID: llmSessionID,
		Rationale:    "[agent_disabled]", Status: "denied",
		PaneExcerpt: truncateExcerpt(s.Content), CreatedAt: now,
	})
	slog.Info("autonomous action denied: agent disabled",
		"agent", s.AgentID, "situation", s.Type, "input", input)
}

// withAgentAutomation is the daemon side of the persistent disable barrier.
// The store coordinates this callback with SetAgentDisabled across processes;
// all audit/send/learn/rate work in fn therefore happens wholly before a
// disable commits, or is denied wholly after it.
func (d *Daemon) withAgentAutomation(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, tr domain.AgentTransition, input string,
	confidence float64, llmConfidence *int, llmOutput, llmSessionID string, now time.Time,
	fn func()) bool {
	disabled, err := d.opt.Store.WithAgentAutomation(ctx, s.AgentID, fn)
	if err != nil {
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonPersistenceFailed,
			Rationale: "agent lifecycle barrier: " + err.Error(),
		}, tr, now)
		return false
	}
	if disabled {
		d.auditAgentDisabled(ctx, s, sig, tr, input, confidence, llmConfidence, llmOutput, llmSessionID, now)
		return false
	}
	return true
}

// consultLLM assembles the consult context, stages the request, and
// launches the operator's LLM CLI — all inside a goroutine, because the
// context assembly shells out to the herdr CLI (deep pane read + pane get)
// and must not stall the main loop; every failure funnels back through
// handleLLMOutcome (NFR-006 timeout handled by the adapter).
func (d *Daemon) consultLLM(ctx context.Context, cfg config.Config, s domain.Situation,
	sig domain.SignatureResult, now time.Time) {

	llm := d.llmPort()
	req := domain.LLMRequest{
		RequestID: fmt.Sprintf("req-%s-%d", s.AgentID, now.UnixNano()),
		SessionID: domain.NewSessionID(),
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		AgentID: s.AgentID, Status: "pending", CreatedAt: now,
		RetryAuditID: s.RetryAuditID,
	}
	d.spawn(func() {
		outcome := llmOutcome{situation: s, sig: sig, request: req}
		err := logging.Guard("llm-consult", func() error {
			// The short name rides on the request ({agent_name}) and the
			// consult context blob; degrade to "" when unresolvable.
			agentName, nerr := d.opt.Store.EnsureAgentName(ctx, s.AgentID)
			if nerr != nil {
				agentName = ""
			}
			req.AgentName = agentName
			contextJSON, cwd := d.consultContext(ctx, cfg, s, agentName, nil, "")
			req.ContextJSON = string(contextJSON)
			// Transient: StageLLMRequest below persists the row without it, so a
			// request rebuilt from that row falls back to hap's own directory.
			req.Cwd = cwd
			if _, err := d.opt.Store.StageLLMRequest(ctx, req); err != nil {
				return fmt.Errorf("staging LLM request failed: %w", err)
			}
			outcome.request = req
			decision, sessionID, err := consultWithSession(ctx, llm, req)
			// The CLI may have minted its own id (codex); keep the one the run
			// ACTUALLY used, on the failure path too — a consult that timed out
			// still left a transcript, and still raises an escalation.
			outcome.request.SessionID = sessionID
			outcome.decision = decision
			return err
		})
		outcome.err = err
		select {
		case d.llmResults <- outcome:
		case <-ctx.Done():
		}
	})
}

// taskReviewContext carries the extra get_context fields for a pre-delivery
// task-list review: the rendered prompt that would be sent (proposed_task), the
// task-list file path, the task under review, and the WHOLE list — every item
// with the reference submit_decision uses to address it. The review reads the
// whole list but acts on the task at hand, so it needs the done items too: that
// is how it tells "already covered" from "next".
type taskReviewContext struct {
	proposedPrompt string
	listPath       string
	currentTask    string
	tasks          []taskRef
	pending        []string
	inProgress     []string
}

// taskGenPort returns the LLM adapter as a TaskGeneratorPort when a
// generate-task CLI is configured, else nil (the capability is optional).
func (d *Daemon) taskGenPort() ports.TaskGeneratorPort {
	tg, ok := d.llmPort().(ports.TaskGeneratorPort)
	if !ok || !tg.GenerateTaskConfigured() {
		return nil
	}
	return tg
}

// generateTask asks the operator LLM to SUGGEST a task for an idle agent that
// has no real pending task — either no task source at all, or a declared
// source whose checklist is exhausted (FR-011 relaxation, and its
// task-source-exhausted extension). Like consultLLM the subprocess runs in a
// goroutine — it shells out to herdr for the pane excerpt and cwd — and the
// suggestion funnels back through handleTaskGenOutcome as an escalation the
// operator confirms or dismisses; it is never auto-acted. A pending
// llm_requests row guards against concurrent generations from bursty idle
// events and lets `l`-retry reuse the same in-flight check.
//
// sourceExhausted reports whether a declared source currently matches
// (exhausted) rather than none existing at all. It is DORMANT: removing
// llm.task_generate_command_start took the refill path with it, so Decide can
// no longer answer ActionGenerateTask for an exhausted source and the only
// production caller always passes false. It is kept, with its max_tasks cap
// guard, because those two belong together — a refill path that came back
// without the cap would bury the operator silently, which is exactly what the
// guard exists to stop. Only tests reach the true branch today.
func (d *Daemon) generateTask(ctx context.Context, cfg config.Config, s domain.Situation,
	sig domain.SignatureResult, tr domain.AgentTransition, now time.Time, sourceExhausted bool) {

	tg := d.taskGenPort()
	if tg == nil {
		return
	}
	// An operator mid-draft is present, and a generation exists only to produce
	// something to send them away with. Asked HERE rather than at the send:
	// nothing is staged before this point (StageLLMRequest lives below), so a
	// refusal strands no llm_requests row for the in-flight guard above to trip
	// on forever — the same bound duplicateAskBeforeLLM's call site relies on.
	//
	// It reads the situation's own capture rather than taking a fresh one: this
	// runs on the select loop, the capture is seconds old, and the cost of being
	// wrong here is one skipped generation that the next attention event redoes.
	// The SEND paths are the ones that re-read (requireIdleForHandout,
	// refuseIfAgentBusy, actionTaskSendHost.Send).
	if typing, known := domain.OperatorTyping(s.AgentType, s.Content); known && typing {
		slog.Info("task generation skipped: an operator has a draft in the composer",
			"agent", s.AgentID)
		return
	}
	// Don't stack a generation onto one already in flight for this agent.
	if pending, err := d.opt.Store.HasPendingLLMConsult(ctx, s.AgentID); err != nil {
		slog.Error("generate-task: pending check failed", "agent", s.AgentID, "error", err)
		return
	} else if pending {
		slog.Info("generate-task skipped: request already in flight", "agent", s.AgentID)
		return
	}

	// A source that has grown past its max_tasks cap must not be topped up:
	// refilling an already-long list just buries the operator, so warn and
	// skip until they prune it. Only the exhausted branch carries a
	// [[task_sources]] entry (and thus a max_tasks); the no-source branch is
	// bootstrapping an empty list, which can never be over the cap. This must
	// stay above StageLLMRequest below — returning after staging would orphan
	// a pending-consult row that the in-flight guard then trips on forever.
	if sourceExhausted {
		agentName, _ := d.opt.Store.EnsureAgentName(ctx, s.AgentID)
		// At-cap counts as full (n >= limit, matching AddTask and the
		// confirm-time append): appending even one generated task to a list
		// already holding max_tasks items would exceed the cap, so generating
		// would only raise escalations every confirm must refuse.
		if m, ok, _ := d.matchTaskSource(ctx, cfg, tr.AgentID, tr.AgentType, tr.WorkspaceID, agentName); ok {
			if n, limit := len(domain.ParseChecklist(string(m.data))), m.src.MaxTasksLimit(); n >= limit {
				name := agentName
				if name == "" {
					name = s.AgentID
				}
				slog.Warn("maximum number of tasks reached — clean up the task list to make room for new tasks; skipping task generation",
					"agent", name, "tasks", n, "max_tasks", limit, "locator", m.locator)
				return
			}
		}
	}

	reason := domain.ReasonNoTaskSource
	if sourceExhausted {
		reason = domain.ReasonTaskSourceExhausted
	}

	req := domain.LLMRequest{
		RequestID: fmt.Sprintf("gentask-%s-%d", s.AgentID, now.UnixNano()),
		SessionID: domain.NewSessionID(),
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		AgentID: s.AgentID, Status: "pending", CreatedAt: now,
	}
	// Stage the pending row synchronously so a second idle event cannot race
	// past the guard above before the goroutine registers the flight.
	if _, err := d.opt.Store.StageLLMRequest(ctx, req); err != nil {
		slog.Error("generate-task: staging request failed", "agent", s.AgentID, "error", err)
		d.escalate(ctx, s, sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonTaskGenFailed,
			Rationale: "staging request failed: " + err.Error(),
		}, tr, now)
		return
	}

	d.spawn(func() {
		outcome := taskGenOutcome{situation: s, sig: sig, tr: tr, request: req, reason: reason}
		err := logging.Guard("generate-task", func() error {
			agentName, nerr := d.opt.Store.EnsureAgentName(ctx, s.AgentID)
			if nerr != nil {
				agentName = ""
			}
			// cwd comes from `pane get`; degrade to empty when the adapter
			// cannot report it (ports.InspectorPort is optional).
			var info domain.PaneInfo
			if insp, ok := d.opt.Herdr.(ports.InspectorPort); ok {
				if pi, perr := insp.PaneInfo(ctx, s.PaneID); perr == nil {
					info = pi
				}
			}
			cwd := agentCwd(info)
			task, sessionID, gerr := generateTaskWithSession(ctx, tg, domain.TaskGenRequest{
				AgentType:   s.AgentType,
				AgentName:   agentName,
				PaneExcerpt: d.paneExcerpt(ctx, cfg, s),
				Cwd:         cwd,
				// The same id staged on the llm_requests row above, so the
				// generation and its record name one conversation.
				SessionID: req.SessionID,
			})
			outcome.request.SessionID = sessionID
			outcome.task = task
			return gerr
		})
		outcome.err = err
		select {
		case d.taskGenResults <- outcome:
		case <-ctx.Done():
		}
	})
}

// handleTaskGenOutcome surfaces a finished idle task generation as an
// escalation: a suggestion the operator confirms (writing a per-agent tasks.md)
// or dismisses on success, or a retryable failure rationale. It never acts on
// the pane itself.
func (d *Daemon) handleTaskGenOutcome(ctx context.Context, res taskGenOutcome) {
	now := d.opt.Clock.Now()
	s := res.situation

	// Clear the pending guard for this agent; a failed write leaves it pending
	// until expireStaleLLMWork reclaims it.
	if err := d.opt.Store.UpdateLLMRequestStatus(ctx, res.request.RequestID, "done"); err != nil {
		slog.Error("marking generate-task request done failed", "request", res.request.RequestID, "error", err)
	}

	// Staleness: generation took up to its timeout — never surface a suggestion
	// for an agent that moved on. If the agent STARTED WORKING (its live herdr
	// status is no longer idle/done), or it now has a matching task source
	// with a REAL pending item, the suggestion is moot — drop it instead of
	// leaving a stale, confirmable escalation. The "REAL pending item" test is
	// what keeps a still-exhausted declared source from counting as "now has a
	// task source" — it would be the same source that triggered the generation,
	// and dropping here would silently discard the suggestion. Unknown status
	// (list error / agent
	// absent) falls through and still surfaces the outcome (fail-safe). The
	// confirm path re-checks too, since the operator may act minutes later.
	if d.agentNotCleanlyIdle(ctx, s.AgentID) {
		slog.Info("generate-task: agent no longer idle; dropping suggestion", "agent", s.AgentID)
		return
	}
	if dt := d.declaredTaskFor(ctx, s); dt != nil && dt.Task != domain.NoTaskContent {
		slog.Info("generate-task: agent now has a task source; dropping suggestion", "agent", s.AgentID)
		return
	}

	if res.err != nil || res.task == "" {
		rationale := "generate-task produced no task"
		if res.err != nil {
			rationale = res.err.Error()
		}
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonTaskGenFailed,
			Rationale: rationale,
		}.WithLLMSession(res.request.SessionID), res.tr, now)
		return
	}

	// Drop the noop sentinel before anything else looks at the text, so it can
	// never be written into a checklist — and later typed into a pane — as if
	// it were work. What is left is still RAW: the confirm path normalizes, and
	// NormalizeGeneratedTasks is not idempotent, so pre-normalizing here would
	// make the two passes disagree and silently drop items (see
	// StripNoopGeneratedLines).
	task, declined := domain.StripNoopGeneratedLines(res.task)

	// Then drop anything naming ANOTHER agent. The generator treats the pane as
	// ground truth and the pane routinely carries a sibling's name — every
	// hand-out hap sends renders "hap task <name> list" into it — so a foreign
	// name comes back as this agent's work (#508). Same line-wise, still-RAW
	// treatment as the sentinel above, and for the same reasons.
	task, foreign := d.stripForeignAgentTasks(ctx, s.AgentID, task)

	// Parse to VALIDATE and to recover the ignored prose. Output that yields no
	// task (a bare horizontal rule, a punctuation-only reply) would otherwise
	// become a confirmable escalation that can ONLY fail when the operator acts
	// on it — the confirm path runs this same parse and refuses. Deciding it
	// here keeps the two verdicts ("is there a task" / "can this be confirmed")
	// from disagreeing. In list mode the rationale is the non-list prose the
	// model wrote around the list, surfaced on the success escalation below.
	tasks, rationale := domain.NormalizeGeneratedTasksWithRationale(task)
	if len(tasks) == 0 {
		// Nothing but sentinels: the model's explicit decline. Park the
		// situation by suggesting the human-readable noop (never the raw
		// sentinel), matching the exhausted-source escalation in domain.Decide
		// — confirming it learns a plain @noop rule through the existing
		// SuggestedAction round-trip. Deliberately NOT ReasonTaskGenFailed: the
		// CLI worked, so offering `l: retry LLM` would only re-ask a model that
		// already answered. Note this rides on res.reason, so a decline for an
		// exhausted DECLARED source learns an operator-backed noop over that
		// source — which takes precedence in Decide but still yields to real
		// pending items (ReasonNoopVsPendingTasks), so a later refill is not
		// parked by it.
		// ABOVE the decline, deliberately: a reply of "- @noop" beside one
		// foreign-name line strips to nothing with declined set, and reporting
		// that as "the model declined" hides the only fact worth knowing. Kept
		// RETRYABLE so `l: retry LLM` can re-ask — unlike a decline, the model
		// has not answered the question that was put to it.
		if len(foreign) > 0 {
			d.escalate(ctx, s, res.sig, domain.Decision{
				Action: domain.ActionEscalate, Reason: domain.ReasonTaskGenFailed,
				Rationale: "generate-task produced no usable task: " + domain.ForeignAgentDropNote(foreign),
			}.WithLLMSession(res.request.SessionID), res.tr, now)
			return
		}
		if declined {
			d.escalate(ctx, s, res.sig, domain.Decision{
				Action: domain.ActionEscalate, Reason: res.reason,
				Rationale:  "generate-task declined: no new task needed",
				Suggestion: domain.ActionNoopSuggestion,
			}.WithLLMSession(res.request.SessionID), res.tr, now)
			return
		}
		// No sentinel and no task IS a broken CLI — keep it retryable so
		// `l: retry LLM` can re-ask.
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonTaskGenFailed,
			Rationale: "generate-task produced no usable task",
		}.WithLLMSession(res.request.SessionID), res.tr, now)
		return
	}

	// Success: surface the suggestion for confirmation. The reason carries
	// what triggered this generation (no_task_source, or
	// task_source_exhausted for a declared source that ran out) so the
	// escalation stays NOT retryable — the operator confirms or dismisses it
	// — while the suggestion carries the generated task for the confirm path.
	// Lead with the drop note for the reason supersededListNote is led with: the
	// tail of a long rationale is exactly where it would otherwise vanish.
	if len(foreign) > 0 {
		rationale = strings.TrimSpace(domain.ForeignAgentDropNote(foreign) + "\n" + rationale)
	}
	d.escalate(ctx, s, res.sig, domain.Decision{
		Action: domain.ActionEscalate, Reason: res.reason,
		// Rationale is the model's non-list prose in list mode (empty in plain
		// mode); escalate() renders it after the "[reason]" tag.
		Rationale:  rationale,
		Suggestion: domain.SuggestTaskPrefix + task,
	}.WithLLMSession(res.request.SessionID), res.tr, now)
}

// stripForeignAgentTasks removes generated lines naming a DIFFERENT agent,
// reporting which names it dropped.
//
// The known set is this NODE's agent names (Store.AgentNames), never the
// fleet's: the echo this exists to catch is THIS node's hand-out template
// rendering into THIS node's pane, and a fleet read would let another machine's
// agent name suppress a legitimate local task.
//
// A read error degrades to no screening and says so. Losing a whole generation
// because the name table could not be read would be the worse failure: the
// suggestion still reaches the operator, who is the gate this path has always
// had.
func (d *Daemon) stripForeignAgentTasks(ctx context.Context, agentID, raw string) (string, []string) {
	names, err := d.opt.Store.AgentNames(ctx)
	if err != nil {
		slog.Warn("generate-task: agent names unreadable; not screening the suggestion for other agents' names",
			"agent", agentID, "error", err)
		return raw, nil
	}
	known := make([]string, 0, len(names))
	for _, name := range names {
		known = append(known, name)
	}
	return domain.StripForeignAgentGeneratedLines(raw, names[agentID], known)
}

// agentNotCleanlyIdle reports whether the agent's LIVE herdr status means it is
// no longer cleanly idle (see domain.AgentBusy: not idle/done/unknown). It
// fails closed to false — an unreadable agent list or an absent agent is
// inconclusive, so the caller does not drop on it. Used to invalidate an idle
// task suggestion the agent has since moved past.
func (d *Daemon) agentNotCleanlyIdle(ctx context.Context, agentID string) bool {
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		return false
	}
	for _, a := range agents {
		if a.AgentID == agentID {
			// Disabled is an unavailable lifecycle state, not merely a busy
			// agent. Let escalate() create the required dismissed audit row.
			if strings.EqualFold(strings.TrimSpace(a.Status), "disabled") {
				return false
			}
			return domain.AgentBusy(a.Status)
		}
	}
	return false
}

// consultContext builds the JSON context handed to the LLM CLI via the
// get_context MCP tool: the classified situation, a pane excerpt, the
// agent's herdr location, and the pane working directory. review is
// non-nil only for a pre-send declared-task review: it adds proposed_task (the
// rendered task under review), task_list_path, current_task, and pending_tasks,
// with an answer_format that frames submit_decision as send (recommend_action)
// vs. decline (@noop) — and lets the LLM pick a different pending task.
// proposedAction is non-empty only for a pre-delivery action review
// (llm.enable_rewrite_action): it adds proposed_action (the learned reply
// about to be typed into the pane) with an answer_format that frames
// submit_decision as adapt (literal text) vs. affirm
// (@proposed_action:send) vs. veto (@noop).
//
// It also returns the agent's own working directory, which the caller pins onto
// the request so the adapter can run the CLI there (llm.run_in_agent_cwd). It is
// returned from HERE rather than resolved by the caller because this function
// already made the `pane get` call that reports it — a second one would cost
// another round trip through herdr on every consult. Empty when herdr could not
// report one, which the adapter reads as "fall back to hap's own directory".
func (d *Daemon) consultContext(ctx context.Context, cfg config.Config, s domain.Situation, agentName string, review *taskReviewContext, proposedAction string) ([]byte, string) {
	excerpt := d.paneExcerpt(ctx, cfg, s)

	// Pane location and cwd come from `pane get`; degrade to empty values
	// when the adapter cannot report them (ports.InspectorPort is optional).
	var info domain.PaneInfo
	if insp, ok := d.opt.Herdr.(ports.InspectorPort); ok {
		var err error
		if info, err = insp.PaneInfo(ctx, s.PaneID); err != nil {
			slog.Warn("pane info for LLM context failed", "pane", s.PaneID, "error", err)
			info = domain.PaneInfo{}
		}
	}
	tabID := s.TabID
	if tabID == "" {
		tabID = info.TabID
	}
	workspaceID := s.WorkspaceID
	if workspaceID == "" {
		workspaceID = info.WorkspaceID
	}

	// "options" and answer-count fields are a wire contract with the MCP server's
	// select_options resolver (mcpserver.consultContextFields) — keep the
	// key names in sync.
	fields := map[string]any{
		"situation_type":   s.Type,
		"agent_type":       s.AgentType,
		"options":          s.Options,
		"permission_verb":  s.PermissionVerb,
		"error_summary":    s.ErrorSummary,
		"pane_excerpt":     excerpt,
		"workspace_id":     workspaceID,
		"tab_id":           tabID,
		"pane_id":          s.PaneID,
		"agent_id":         s.AgentID,
		"agent_session_id": info.AgentSessionID,
		"agent_name":       agentName,
		"cwd":              info.Cwd,
		"foreground_cwd":   info.ForegroundCwd,
		"no_reply_option":  "if the agent needs no reply (it finished or is only reporting status), submit_decision with recommend_action \"@noop\" to explicitly do nothing",
	}
	answerCount := s.EffectiveAnswerCount()
	if answerCount > 1 {
		fields["mcq_kind"] = s.MCQKind
		fields["answer_count"] = answerCount
		var answer string
		if s.MCQKind == domain.MCQCodexQuestions {
			fields["question_count"] = answerCount
			answer = fmt.Sprintf("this is a Codex multi-question form with %d questions. The pane excerpt lists every question in order. submit_decision select_options must contain exactly %d entries, one choice per question; there is no Submit pseudo-option", answerCount, answerCount)
		} else {
			// Retain the established field for prompt/client compatibility.
			fields["tab_count"] = answerCount
			answer = fmt.Sprintf(
				"this is a multi-tab question form with %d tabs (the final tab is Submit); the pane excerpt lists every question in order. submit_decision select_options is a list of exactly %d entries, one per tab in order including Submit, e.g. [1, 2, 3, 2, 1]",
				answerCount, answerCount)
		}
		if kinds, anyMulti := tabSelectKinds(s.EffectiveAnswerMultiSelect()); anyMulti {
			fields["tab_select_kinds"] = kinds
			answer += ". Some tabs are MULTI-SELECT (tab_select_kinds marks each tab \"single\" or \"multi\"; a multi-select question shows `[ ]` checkboxes on its options): for a multi-select tab pass an ARRAY of the option numbers to toggle instead of a single integer, e.g. [1, [1, 3], 2] chooses option 1 on tab 1, toggles options 1 and 3 on tab 2, and option 2 on tab 3" +
				". An option already rendered `[✔]` is ALREADY ticked (a previous, unfinished delivery): still list every option you want selected — the complete desired set for that tab, not the difference — because the keys are pressed only for the boxes that are not already ticked, and any box you leave out is never cleared"
		}
		fields["answer_format"] = answer
	} else if len(s.Options) > 0 {
		answer := "answer with submit_decision select_options: a one-element list with the 1-based number of the chosen option, e.g. [2]"
		if s.Type == domain.SituationApproval {
			// Guidance only — the deterministic guard is NarrowestAgyApproval,
			// because a prompt cannot be relied on for a safety property.
			answer += ". Choose the NARROWEST option that satisfies this one request: an option that also " +
				"grants future requests (\"and always allow…\", \"don't ask again\", \"Persist to settings.json\") " +
				"pre-authorises commands nobody will be asked about again, so prefer the plain approval even when " +
				"a broader option is offered"
		}
		fields["answer_format"] = answer
	} else if s.Type == domain.SituationApproval || s.Type == domain.SituationChoice {
		fields["answer_format"] = "no numbered options were detected on the pane: answer with submit_decision recommend_action — the literal text the prompt expects (e.g. \"y\" for a y/n confirmation)"
	}
	// A matched [[task_sources]] entry is surfaced on every consult, not just
	// the pre-send review below — the LLM should know the agent's backlog
	// state regardless of what situation triggered this consult. The review
	// path below already has a fresh read of the same file (review.pending/
	// review.inProgress), so reuse it there instead of reading the file a
	// third time.
	if review != nil {
		fields["task_list_path"] = review.listPath
		fields["pending_task_count"] = len(review.pending)
		if p := taskPreview(review.pending); p != "" {
			fields["next_pending_task"] = p
		}
		fields["in_progress_task_count"] = len(review.inProgress)
		if p := taskPreview(review.inProgress); p != "" {
			fields["first_in_progress_task"] = p
		}
	} else if summary, ok := d.taskSourceSummary(ctx, cfg, s, workspaceID, agentName); ok {
		fields["task_list_path"] = summary.path
		fields["pending_task_count"] = summary.pendingCount
		if summary.nextPending != "" {
			fields["next_pending_task"] = summary.nextPending
		}
		fields["in_progress_task_count"] = summary.inProgressCount
		if summary.firstInProgress != "" {
			fields["first_in_progress_task"] = summary.firstInProgress
		}
	}
	// Pre-delivery task-list review: the daemon is about to auto-send a task
	// from this agent's checklist. The LLM gets ONE look at the whole list and
	// may revise it and choose which task actually ships, in one round trip.
	if review != nil {
		fields["proposed_task"] = review.proposedPrompt
		fields["current_task"] = review.currentTask
		// Omitted rather than null when the re-read failed: an absent key reads
		// as "no list to show you", a null one reads like an empty checklist.
		if len(review.tasks) > 0 {
			fields["tasks"] = review.tasks
		}
		fields["pending_tasks"] = review.pending
		fields["answer_format"] = "the daemon is about to send this idle agent a task from its checklist. " +
			"current_task is the task at hand, proposed_task is the exact instruction that would be sent, " +
			"task_list_path is the checklist file, and tasks lists EVERY item with the reference you use to address it " +
			"(`ref`, its declared id like \"3.4\" when it has one, else a position like \"#3\"), its position and its status. " +
			"Read the whole list, but act on the task at hand. In ONE submit_decision call: " +
			"`task_actions` is an ordered series of edits applied in sequence — " +
			"{\"op\":\"done\",\"task\":REF} when a task is already finished, " +
			"{\"op\":\"delete\",\"task\":REF} when it is no longer valid, " +
			"{\"op\":\"edit\",\"task\":REF,\"text\":\"...\"} when it is stale or wrong, " +
			"{\"op\":\"move\",\"task\":REF,\"to\":N} when it should run later (destination is a position; a task keeps its id when it moves; siblings only), " +
			"{\"op\":\"add\",\"text\":\"...\",\"as\":\"n1\"} to break an over-large task into pieces (`as` is a handle you can reference before the list numbers it). " +
			"Each action resolves against the list the previous ones produced — prefer declared ids, since a position shifts under a preceding delete or move. " +
			"`send_task` is then the REFERENCE of the task to deliver, resolved against the final list. It is an id, never text: " +
			"the daemon renders the prompt from the list itself, so never copy task text into send_task. " +
			"To send the task at hand unchanged, just name it in send_task and submit no actions. " +
			"send_task \"@noop\" is accepted ONLY when, after your actions, no pending task remains — say so in the rationale. " +
			"Always include confident_score: below the operator's threshold the whole submission is discarded — both your edits and your task choice — and the original task is sent unchanged. " +
			"Nothing here escalates to a human: if your review cannot be applied, the daemon simply sends the original task"
	}
	// Pre-delivery action review: a learned rule already resolved the reply;
	// ask the LLM to adapt it to the live pane, affirm it, or veto the send.
	// A review failure or veto never surfaces here — the daemon falls back to
	// sending the original (handleActionReviewOutcome), so the instruction
	// frames the review as advisory, not gating.
	if proposedAction != "" {
		fields["proposed_action"] = proposedAction
		fields["answer_format"] = "this agent's automation resolved a learned reply that is about to be typed into the pane: proposed_action is the exact text. Review it against the live pane. To send it unchanged, submit_decision recommend_action \"@proposed_action:send\". To adapt it to what the pane currently shows, put the full replacement text in recommend_action — it is sent verbatim, so never submit commentary or partial edits. If nothing should be sent at all (the pane resolved itself, or a reply would do harm), submit_decision recommend_action \"@noop\" with a one-sentence rationale. If the review cannot decide, the daemon sends the original text unchanged"
	}
	contextJSON, _ := json.Marshal(fields)
	return contextJSON, agentCwd(info)
}

// agentCwd picks the directory an agent is actually working in: the foreground
// process's cwd when herdr reports one (the agent may have cd'd since the pane
// was created), else the pane's. Empty when neither is known.
//
// The same precedence as generateTask and learnFromUser — kept in one place so
// the three cannot drift apart.
func agentCwd(info domain.PaneInfo) string {
	if cwd := strings.TrimSpace(info.ForegroundCwd); cwd != "" {
		return cwd
	}
	return strings.TrimSpace(info.Cwd)
}

// tabSelectKinds renders per-tab select kinds ("single"/"multi") for the LLM
// consult context and reports whether any tab is multi-select. Returns
// (nil, false) when no per-tab metadata is present (e.g. a form that was not
// swept), so the consult falls back to the single-select-only phrasing.
func tabSelectKinds(multi []bool) ([]string, bool) {
	if len(multi) == 0 {
		return nil, false
	}
	kinds := make([]string, len(multi))
	any := false
	for i, m := range multi {
		if m {
			kinds[i] = "multi"
			any = true
		} else {
			kinds[i] = "single"
		}
	}
	return kinds, any
}

// paneExcerpt reads a deep pane excerpt (last llm.pane_excerpt_chars) for
// LLM-facing context. It reads the VISIBLE screen: the consuming "recent"
// delta was already drained by this transition's classification read, so a
// ReadPane here would often return just the cursor line. A failed or empty
// read keeps the classification snapshot (~10 chars/line is a conservative
// floor for the line count).
func (d *Daemon) paneExcerpt(ctx context.Context, cfg config.Config, s domain.Situation) string {
	chars := excerptCharsFor(cfg)
	// A multi-tab situation carries the swept aggregate (every question in
	// order); a fresh read would see only the currently focused tab. Take
	// the HEAD when it exceeds the excerpt cap — the consult contract says
	// the questions appear in order, so question 1 must never be cut.
	if s.EffectiveAnswerCount() > 1 {
		return truncateRunes(s.Content, chars)
	}
	excerpt := s.Content
	lines := chars / 10
	if lines < d.opt.PaneReadLines {
		lines = d.opt.PaneReadLines
	}
	if deep, err := d.readVisible(ctx, s.PaneID, lines); err == nil && strings.TrimSpace(deep) != "" {
		excerpt = deep
	} else if err != nil {
		slog.Warn("deep pane read for LLM context failed; using classification snapshot",
			"pane", s.PaneID, "error", err)
	}
	if strings.EqualFold(s.AgentType, "codex") {
		excerpt = domain.StripCodexComposer(excerpt)
	}
	return tail(excerpt, chars)
}

// startActionReview hands a literal outbound text to the consult LLM
// (llm.enable_rewrite_action) for a pre-delivery review. The subprocess runs
// in a goroutine — it must never stall the main loop — and the send completes
// in handleActionReviewOutcome. One flight per agent: a duplicate transition
// for the same signature is dropped, a new situation cancels and supersedes
// the old flight. The review must never block the send: a pending consult
// already in flight for this agent, or a staging failure, delivers the
// original text directly instead of stacking or dropping.
func (d *Daemon) startActionReview(ctx context.Context, s domain.Situation,
	sig domain.SignatureResult, dec domain.Decision, tr domain.AgentTransition, learned string) {

	cfg, allow, _ := d.snapshot()
	now := d.opt.Clock.Now()
	llm := d.llmPort()

	// A review that never runs is a review failure: deliver the original
	// through the same fallback template as handleActionReviewOutcome's
	// degrade path, so the operator's failure framing is consistent
	// wherever the review died (passthrough by default). The wrapped form
	// is re-screened like the handler's — act() only vetted the raw
	// original, and a template's framing could complete a pattern it
	// did not (SC-5).
	deliverOriginal := func(why string) {
		slog.Warn("action review skipped; sending original", "agent", s.AgentID, "reason", why)
		agentName, err := d.opt.Store.EnsureAgentName(ctx, s.AgentID)
		if err != nil {
			agentName = ""
		}
		outbound := domain.ApplyRewriteFallback(cfg.LLM.RewriteActionFallbackTemplate, dec.Input, agentName)
		escalateFallback := func(reason domain.EscalateReason, why string) {
			d.escalate(ctx, s, sig, domain.Decision{
				Action: domain.ActionEscalate, Reason: reason,
				Rationale:  "action-review fallback: " + why,
				Confidence: dec.Confidence,
				Suggestion: actionReviewSuggestion(s.Type, learned, dec.Input),
			}, tr, now)
		}
		if hit, matched := allow.Match(s.AgentType, outbound); matched {
			escalateFallback(domain.ReasonNeverAutoMatch, hit.Diagnostic())
			return
		}
		if why := d.actionRefused(s.AgentType, outbound); why != "" {
			escalateFallback(domain.ReasonNeverAutoMatch, why)
			return
		}
		if hit, sus := allow.SuspectedIrreversible(s.AgentType, outbound); sus {
			escalateFallback(domain.ReasonSuspectedIrrevers, hit.Diagnostic())
			return
		}
		d.deliverAutonomous(ctx, s, sig, dec, tr, delivery{
			sendText: outbound, input: outbound,
			rationale: dec.Rationale + "; action review skipped (" + why + "); fallback template applied",
			learned:   learned,
		}, now)
	}

	// One flight per agent: a duplicate transition for the same signature is
	// dropped (its review is already running). A DIFFERENT-signature flight
	// cannot exist here — decideAndAct cancels (and expires) it before act()
	// dispatches — so any other pending consult row below is a foreign one.
	d.mu.Lock()
	if fl, ok := d.preDeliveryReviewInFlight[s.AgentID]; ok && fl.signature == sig.Signature {
		d.mu.Unlock()
		slog.Info("action review already in flight for this situation; dropping duplicate",
			"agent", s.AgentID)
		return
	}
	d.mu.Unlock()

	// Don't stack onto a consult already in flight for this agent (same
	// guard as task review) — but unlike a review-gated flow, degrade to
	// the direct send rather than dropping the learned action.
	if pending, err := d.opt.Store.HasPendingLLMConsult(ctx, s.AgentID); err != nil {
		deliverOriginal("pending-consult check failed: " + err.Error())
		return
	} else if pending {
		deliverOriginal("consult already in flight")
		return
	}

	req := domain.LLMRequest{
		RequestID: fmt.Sprintf("actreview-%s-%d", s.AgentID, now.UnixNano()),
		SessionID: domain.NewSessionID(),
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		AgentID: s.AgentID, Status: "pending", CreatedAt: now,
		ActionReview: true, ProposedAction: dec.Input,
	}
	// Stage the pending row synchronously (context filled off-loop below) so
	// a second transition cannot race past the pending-consult guard before
	// the goroutine registers anything. Mirrors consultDeclaredTask.
	if _, err := d.opt.Store.StageLLMRequest(ctx, req); err != nil {
		deliverOriginal("staging failed: " + err.Error())
		return
	}

	rctx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.preDeliveryReviewSeq++
	token := d.preDeliveryReviewSeq
	d.preDeliveryReviewInFlight[s.AgentID] = preDeliveryReviewFlight{
		signature: sig.Signature, requestID: req.RequestID, token: token, cancel: cancel,
	}
	d.mu.Unlock()

	d.spawn(func() {
		// The short name rides on the request ({agent_name}) and is reused
		// for the fallback template if the review degrades; degrade to "".
		agentName, err := d.opt.Store.EnsureAgentName(rctx, s.AgentID)
		if err != nil {
			agentName = ""
		}
		outcome := actionReviewOutcome{
			situation: s, sig: sig, tr: tr, dec: dec, learned: learned,
			fallback: cfg.LLM.RewriteActionFallbackTemplate, agentName: agentName,
			token: token,
		}
		outcome.err = logging.Guard("llm-action-review", func() error {
			req.AgentName = agentName
			contextJSON, cwd := d.consultContext(rctx, cfg, s, agentName, nil, dec.Input)
			req.ContextJSON = string(contextJSON)
			req.Cwd = cwd
			if err := d.opt.Store.UpdateLLMRequestContext(rctx, req.RequestID, req.ContextJSON); err != nil {
				return fmt.Errorf("staging LLM request context failed: %w", err)
			}
			decision, sessionID, err := consultWithSession(rctx, llm, req)
			// req is copied into outcome.request after this guard returns, so
			// updating it here is what carries the id the run actually used.
			req.SessionID = sessionID
			outcome.decision = decision
			return err
		})
		outcome.request = req
		select {
		case d.actionReviewResults <- outcome:
		case <-ctx.Done():
		}
	})
}

// actionReviewSuggestion formats the original action as an escalation
// suggestion the front-ends' Confirm flow can replay (same prefixes
// SuggestedAction parses), for the rare case a review outcome must escalate.
func actionReviewSuggestion(sitType domain.SituationType, learned, original string) string {
	switch sitType {
	case domain.SituationApproval:
		return "respond: " + original
	case domain.SituationChoice:
		return "choose: " + original
	case domain.SituationError:
		return "on error: " + original
	case domain.SituationIdle:
		if learned == domain.ActionNextInferredTask {
			return "send inferred next task: " + original
		}
		return "send next declared task: " + original
	}
	return original
}

// handleActionReviewOutcome finalizes an async outbound action review: the
// reviewed text is re-gated through every safety control (the reviewer is an
// LLM authoring outbound text — FR-015 applies) and delivered. A review
// failure never blocks the send — it degrades to the original as-is (or the
// configured rewrite_action_fallback_template); only safety trips on that
// degraded form escalate. The consult confidence gate deliberately does NOT
// apply here (the review is advisory; a learned rule already earned the
// send), though the LLM's self-reported score still lands on the audit row.
// Two sentinels short-circuit the review: "@proposed_action:send" sends the
// original verbatim (bypassing any fallback template), and "@noop" sends
// nothing at all — the LLM judged that no reply is better than this send.
func (d *Daemon) handleActionReviewOutcome(ctx context.Context, res actionReviewOutcome) {
	s := res.situation

	// A superseded flight must never send: a newer situation owns the pane.
	// Its staged row was already expired by cancelPreDeliveryReviewExcept, so
	// only the live flight's row is resolved to "done" below — a late
	// outcome must not repaint cancelled work as completed.
	d.mu.Lock()
	fl, ok := d.preDeliveryReviewInFlight[s.AgentID]
	if !ok || fl.token != res.token {
		d.mu.Unlock()
		slog.Info("action-review outcome superseded; dropping", "agent", s.AgentID)
		if res.decision != nil {
			if err := d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, "expired"); err != nil {
				slog.Error("llm decision status update failed", "error", err)
			}
		}
		return
	}
	delete(d.preDeliveryReviewInFlight, s.AgentID)
	d.mu.Unlock()
	fl.cancel()

	// Resolving the request keeps llm_requests hygienic on every later exit
	// path (mirrors handleLLMOutcome); a failed write is reclaimed by
	// expireStaleLLMWork.
	if err := d.opt.Store.UpdateLLMRequestStatus(ctx, res.request.RequestID, "done"); err != nil {
		slog.Error("marking action-review request done failed",
			"request", res.request.RequestID, "error", err)
	}

	// The submitted action, defensively re-normalized like handleLLMOutcome
	// (a row staged by an older binary must not slip a noop spelling into
	// the pane as literal text). The self-reported score rides on the audit
	// row for observability; it never gates the review.
	reviewed := ""
	var llmConf *int
	if res.decision != nil {
		reviewed = domain.NormalizeNoopAction(res.decision.Action)
		if res.decision.ConfidentScore >= 0 {
			score := res.decision.ConfidentScore
			llmConf = &score
		}
	}

	cfg, allow, cls := d.snapshot()
	now := d.opt.Clock.Now()
	if disabled, err := d.opt.Store.AgentDisabled(ctx, s.AgentID); err == nil && disabled {
		d.auditAgentDisabled(ctx, s, res.sig, res.tr, res.dec.Input,
			res.dec.Confidence, llmConf, reviewed, res.request.SessionID, now)
		if res.decision != nil {
			d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, "rejected")
		}
		return
	} else if err != nil {
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonPersistenceFailed,
			Rationale: "disabled-state read after action review: " + err.Error(),
		}, res.tr, now)
		return
	}

	isNoop := false
	escalateWith := func(reason domain.EscalateReason, why string) {
		suggestion := actionReviewSuggestion(s.Type, res.learned, res.dec.Input)
		if isNoop {
			// The LLM advised silence — suggesting the original send would
			// invert that. The suggestion text round-trips to @noop on a
			// confirm (suggestionAction); raw "@noop" is never shown.
			suggestion = domain.ActionNoopSuggestion
		}
		if res.decision != nil {
			d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, "rejected")
		}
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: reason, Rationale: why,
			Confidence: res.dec.Confidence, LLMConfidence: llmConf,
			Suggestion: suggestion,
		}, res.tr, now)
	}

	// Final text: the reviewed action, or — on any failure, including safety
	// trips on the reviewed form — the original via the fallback template
	// (passthrough by default).
	final := strings.TrimSpace(reviewed)
	note := "rewritten by llm.command (rewrite action)"
	llmOutput := ""
	// discarded marks a degraded review, so the decision row is resolved as
	// rejected below — the model's output was NOT what got delivered.
	discarded := false
	degrade := func(why string) {
		discarded = true
		final = domain.ApplyRewriteFallback(res.fallback, res.dec.Input, res.agentName)
		note = "action review " + why + "; fallback template applied"
	}
	switch {
	case res.err != nil:
		degrade(fmt.Sprintf("failed (%v)", res.err))
		llmOutput = res.err.Error()
	case res.decision == nil:
		degrade("returned no decision")
	case domain.IsNoopAction(final):
		// Handled after the kill-switch check below: nothing will be sent.
		isNoop = true
	case strings.EqualFold(final, domain.ActionSendProposedAction):
		// The LLM affirmed the original — send it verbatim, bypassing even
		// a custom fallback template (that frames failures, not agreements).
		final = res.dec.Input
		note = "review affirmed original (" + domain.ActionSendProposedAction + ")"
		llmOutput = domain.ActionSendProposedAction
	case final == "":
		degrade("produced empty output")
	case final == domain.ActionSendProposed:
		// The task-review sentinel is meaningless here and must never reach
		// the pane as literal text.
		llmOutput = "discarded review: " + final
		degrade("submitted the task-review sentinel outside a task review")
	case len(final) > maxReviewOutput:
		// The result is SENT to a pane — a truncated half-instruction is
		// worse than the safe fallback, so oversized output degrades.
		llmOutput = fmt.Sprintf("discarded review: oversized output (%d bytes > %d cap)",
			len(final), maxReviewOutput)
		degrade("produced oversized output")
	default:
		// The LLM's actual output always lands on the audit row (LLMOutput)
		// — on a clean review it is also the delivered text.
		llmOutput = final
		if hit, matched := allow.Match(s.AgentType, final); matched {
			llmOutput = "discarded review: " + truncateRunes(final, 500)
			degrade("output matched never-auto " + hit.Diagnostic())
		} else if why := d.actionRefused(s.AgentType, final); why != "" {
			llmOutput = "discarded review: " + truncateRunes(final, 500)
			degrade("output matched never-auto action " + why)
		} else if hit, sus := allow.SuspectedIrreversible(s.AgentType, final); sus {
			llmOutput = "discarded review: " + truncateRunes(final, 500)
			degrade("output tripped irreversible " + hit.Diagnostic())
		}
	}

	// Safety controls are never bypassed (SC-5): the final text — even the
	// fallback-wrapped original, whose framing could complete a pattern the
	// raw original did not — is screened once more, and the world may have
	// changed since Decide ran (kill switch, rate, the pane itself).
	kill, err := d.opt.Store.LatestKillEvent(ctx)
	if err != nil || domain.KillStateActive(kill) {
		escalateWith(domain.ReasonDaemonPaused, "at action review")
		return
	}
	if isNoop {
		// The review LLM vetoed the send ("@noop"): nothing goes to the
		// pane. The rate guard still runs (D3 — a noop-forever loop must
		// eventually hit the consecutive ceiling and surface to a human),
		// but the never-auto screens and the staleness re-read are skipped:
		// they vet outbound text and stale injections, and there is no send.
		rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID)
		if err != nil {
			// Fail closed: an unreadable rate row must not skip the guard.
			escalateWith(domain.ReasonPersistenceFailed, "rate read failed at action review: "+err.Error())
			return
		}
		// D3: a noop is NOT an idle hand-out (nothing is delivered), so it is
		// gated normally — a consult-and-noop-forever loop must still hit the
		// consecutive ceiling and surface to a human.
		if ok, reason := domain.CheckRate(*rate, now, domain.RateLimits{
			MaxConsecutive: cfg.Limits.MaxConsecutiveAutoPrompts,
			MaxPerMinute:   cfg.Limits.MaxAutoPromptsPerMinute,
			Inert:          d.limitsInert(ctx, cfg),
		}, false); !ok {
			escalateWith(reason, "at action review")
			return
		}
		d.deliverActionReviewNoop(ctx, res, llmConf, now)
		return
	}
	if hit, matched := allow.Match(s.AgentType, final); matched {
		escalateWith(domain.ReasonNeverAutoMatch, "action review: "+hit.Diagnostic())
		return
	}
	if why := d.actionRefused(s.AgentType, final); why != "" {
		escalateWith(domain.ReasonNeverAutoMatch, "action review action: "+why)
		return
	}
	if hit, sus := allow.SuspectedIrreversible(s.AgentType, final); sus {
		escalateWith(domain.ReasonSuspectedIrrevers, "action review: "+hit.Diagnostic())
		return
	}
	rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID)
	if err != nil {
		// Fail closed: an unreadable rate row must not skip the guard.
		escalateWith(domain.ReasonPersistenceFailed, "rate read failed at action review: "+err.Error())
		return
	}
	// No consecutive-ceiling exemption here: the action review only ever runs
	// on a learned free-text send, never on a declared task (act() skips it for
	// @next_task:declared), so nothing reaching this point is an unattended
	// idle task hand-out — the one case domain.CheckRate exempts.
	if ok, reason := domain.CheckRate(*rate, now, domain.RateLimits{
		MaxConsecutive: cfg.Limits.MaxConsecutiveAutoPrompts,
		MaxPerMinute:   cfg.Limits.MaxAutoPromptsPerMinute,
		Inert:          d.limitsInert(ctx, cfg),
	}, false); !ok {
		escalateWith(reason, "at action review")
		return
	}

	// Staleness: the review took up to its timeout — never inject into a
	// pane that moved on. Re-classify the visible screen with the original
	// transition status. Signature equality is required only for
	// approval/choice/error: idle signatures hash a masked content head
	// that legitimately differs between the visible re-read and the
	// original consuming "recent" read, so idle matches on type alone.
	pane, err := d.readVisible(ctx, s.PaneID, d.opt.PaneReadLines)
	if err != nil {
		escalateWith(domain.ReasonHerdrUnreachable, "pane re-read failed: "+err.Error())
		return
	}
	current := cls.Classify(s.AgentType, res.tr.Status, pane)
	current.AgentID, current.PaneID, current.WorkspaceID = s.AgentID, s.PaneID, s.WorkspaceID
	current.Status = res.tr.Status
	if current.Type != s.Type {
		slog.Info("situation changed during action review; dropping send",
			"agent", s.AgentID, "was", s.Type, "now", current.Type)
		if res.decision != nil {
			d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, "expired")
		}
		return
	}
	if s.Type != domain.SituationIdle {
		// Compare raw content hashes: the staged signature may have been
		// semantically remapped onto another key, but Raw always reflects
		// the pane content as read, so equal Raw means the pane held still.
		// A large pane-tail salient may also have drifted by up to
		// staleDeferredSendJitterPercent while the review ran — the situation type is
		// already asserted equal above, which is what the fuzzy compare cannot
		// see (see domain.SignatureHeldStill).
		freshSig := domain.ComputeSignatureN(current, cfg.Embedding.PaneSalientChars)
		if !domain.SignatureHeldStill(res.sig, freshSig, staleDeferredSendJitterPercent) {
			slog.Info("signature changed during action review; dropping send", "agent", s.AgentID)
			if res.decision != nil {
				d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, "expired")
			}
			return
		}
		if freshSig.Raw != res.sig.Raw {
			slog.Info("pane drifted within the jitter tolerance during action review; proceeding",
				"agent", s.AgentID, "jitter_percent", staleDeferredSendJitterPercent)
		}
	}
	// The idle policy tolerates changed content, so the FRESH pane must be
	// re-screened the way handleTransition screened the original: Decide's
	// veto ran against content that may no longer be what's on screen.
	if hit, matched := allow.Match(s.AgentType, domain.IrreversibleScanContent(current, "")); matched {
		escalateWith(domain.ReasonNeverAutoMatch,
			hit.Diagnostic()+" (at action review)")
		return
	}
	if hit, sus := allow.SuspectedIrreversible(s.AgentType,
		domain.IrreversibleScanContent(current, "")); sus {
		escalateWith(domain.ReasonSuspectedIrrevers,
			hit.Diagnostic()+" (at action review)")
		return
	}

	// The rewrite exists to adapt a reply to what the pane now shows, so this
	// is where an adapted MENU answer is checked — `pane` is the visible
	// re-read verified current above, and it is the only read on this path that
	// sees the live option set (the act path let this through precisely because
	// its consuming "recent" snapshot showed no menu). A rewritten label that
	// still matches nothing must escalate: sent literally, its Enter commits the
	// caret's option. It is also mapped to the option's DIGIT, like every other
	// send path — a menu ignores the label text.
	// agy forms are answered by their keystroke deliverer from the act path and
	// never reach the rewrite; refused here so a rewritten reply can never be
	// typed into one with a trailing Enter should that ever change.
	if domain.AgyFormSituation(current.Type, s.AgentType) {
		escalateWith(domain.ReasonReplyWithheld,
			"an agy form is answered by its keystroke deliverer, never a rewritten reply (decided: "+final+")")
		return
	}
	if domain.UnmatchedMenuReply(current.Type, s.AgentType, pane, final) {
		escalateWith(domain.ReasonUnfamiliarOptions,
			"rewritten reply matches none of the offered options: "+final)
		return
	}
	// sendText carries the digit, input keeps the label — the same split the
	// act path makes, so the audit row and what is learned still read as the
	// answer a human recognizes rather than a bare keystroke.
	sendText, menuDigit := domain.DeliverOutbound(current.Type, s.AgentType, pane, final)
	if d.claudeMenuPaneBusy(current.Type, s.AgentType, s.AgentID, menuDigit) {
		escalateWith(domain.ReasonPaneBusy,
			"another pane interaction is in flight for this agent; not delivering concurrently")
		return
	}

	original := truncateRunes(res.dec.Input, 200)
	delivered := d.deliverAutonomous(ctx, s, res.sig, res.dec, res.tr, delivery{
		sendText:      sendText,
		menuDigit:     menuDigit,
		decided:       pane,
		input:         final,
		rationale:     fmt.Sprintf("%s; %s (original: %q)", res.dec.Rationale, note, original),
		llmOutput:     llmOutput,
		llmSessionID:  res.request.SessionID,
		learned:       res.learned,
		llmConfidence: llmConf,
	}, now)
	if res.decision != nil {
		// Resolve the decision AFTER delivery so the trail stays honest: a
		// degraded review delivered the fallback (its output was discarded),
		// and a blocked audit write or failed send delivered nothing — both
		// are rejected, never accepted.
		status := "accepted"
		if discarded || !delivered {
			status = "rejected"
		}
		if err := d.opt.Store.UpdateLLMDecisionStatus(ctx, res.decision.ID, status); err != nil {
			slog.Error("llm decision status update failed", "error", err)
		}
	}
}

// handleLLMOutcome re-gates a staged LLM submission through the same safety
// controls before acting; every failure path escalates (FR-010, SC-5).
func (d *Daemon) handleLLMOutcome(ctx context.Context, res llmOutcome) {
	cfg, allow, _ := d.snapshot()
	now := d.opt.Clock.Now()
	s := res.situation
	// The reconstructed transition must carry the status herdr actually
	// reported (kept on the situation at classify time): the escalation
	// trigger renders it, and a fabricated "blocked" misled operators
	// whenever the consulted pane was really idle/done.
	tr := domain.AgentTransition{AgentID: s.AgentID, PaneID: s.PaneID, Status: s.Status}

	// Resolving the request clears the retry guard for this agent; a failed
	// write leaves it pending until expireStaleLLMWork reclaims it.
	if err := d.opt.Store.UpdateLLMRequestStatus(ctx, res.request.RequestID, "done"); err != nil {
		slog.Error("marking LLM request done failed", "request", res.request.RequestID, "error", err)
	}

	if res.err != nil || res.decision == nil {
		reason := domain.ReasonLLMNoSubmit
		if res.err != nil && strings.Contains(res.err.Error(), "timeout") {
			reason = domain.ReasonLLMTimeout
		}
		if res.err != nil && strings.Contains(res.err.Error(), "staging LLM request") {
			reason = domain.ReasonPersistenceFailed
		}
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: reason,
			Rationale: fmt.Sprintf("%v", res.err),
		}.WithLLMSession(res.request.SessionID), tr, now)
		return
	}

	llmDec := res.decision
	// Defensive re-normalization: the MCP server already normalizes, but a
	// row staged by an older binary (or written directly) must not slip a
	// noop spelling into the pane as literal text.
	llmDec.Action = domain.NormalizeNoopAction(llmDec.Action)
	// The sentinels only mean something on the review that carries their
	// referent: "send the proposed action" on an action review (see
	// handleActionReviewOutcome) and "send the reviewed task" on a
	// pre-delivery task review (see tasklistreview.go) — neither of which
	// enters this function. Anywhere else there is nothing to expand them to,
	// so they must never reach the pane as literal text. Escalate WITHOUT a
	// suggestion rather than via reject(), which would surface the raw
	// sentinel as confirmable — an operator confirm --send would then type it
	// into the pane.
	if llmDec.Action == domain.ActionSendProposed || llmDec.Action == domain.ActionSendProposedAction {
		d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "rejected")
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonLLMNoSubmit,
			Rationale: fmt.Sprintf("LLM submitted the %q sentinel outside the review that defines it", llmDec.Action),
		}.WithLLMSession(res.request.SessionID), tr, now)
		return
	}
	isNoop := domain.IsNoopAction(llmDec.Action)
	if isNoop {
		llmDec.OptionID = ""
	}
	// rejectAs marks the consult's decision rejected and raises the outcome.
	// `forced` is normally empty; when set, the row is RECORDED as dismissed
	// instead of queued for the operator (see escalateWith).
	rejectAs := func(reason domain.EscalateReason, why string, forced string) {
		d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "rejected")
		suggested := llmDec.Action
		if isNoop {
			// Raw "@noop" is never surfaced to humans.
			suggested = domain.ActionNoopSuggestion
		}
		// Surface the agent's self-reported confidence on the escalation so
		// the operator can weigh the suggestion (-1 = not reported).
		if llmDec.ConfidentScore >= 0 {
			conf := fmt.Sprintf("llm confidence %d/100", llmDec.ConfidentScore)
			if why == "" {
				why = conf
			} else {
				why += "; " + conf
			}
		}
		// A retry result is itself the thing the operator asked to inspect, so
		// preserve the model's fresh rationale.
		if res.request.RetryAuditID != 0 {
			if r := strings.TrimSpace(llmDec.Rationale); r != "" {
				if why != "" {
					why += "; "
				}
				why += "LLM: " + r
			}
		}
		// Carry the LLM's self-reported score onto the escalation's audit row
		// (0-100); -1 means the agent reported none, so leave it nil.
		var llmConf *int
		if llmDec.ConfidentScore >= 0 {
			score := llmDec.ConfidentScore
			llmConf = &score
		}
		d.escalateWith(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: reason, Rationale: why,
			LLMConfidence: llmConf,
			Suggestion:    "LLM suggested: " + suggested,
		}.WithLLMSession(res.request.SessionID), tr, now, forced)
	}
	reject := func(reason domain.EscalateReason, why string) {
		rejectAs(reason, why, "")
	}

	// Re-gate: kill switch, never-auto patterns, heuristic, rate — the LLM can never
	// bypass safety controls.
	kill, err := d.opt.Store.LatestKillEvent(ctx)
	if err != nil || domain.KillStateActive(kill) {
		reject(domain.ReasonDaemonPaused, "at LLM promotion")
		return
	}
	// The never-auto match and the heuristic both scan the situation's
	// actionable region (pending dialog + outbound task text), not the full
	// scrollback, so stale narration doesn't veto a benign action (FR-015/FR-016).
	declaredPrompt := ""
	if dt := d.declaredTaskFor(ctx, s); dt != nil {
		declaredPrompt = dt.Prompt()
	}
	scan := domain.IrreversibleScanContent(s, declaredPrompt)
	if hit, matched := allow.Match(s.AgentType, scan); matched {
		reject(domain.ReasonNeverAutoMatch, hit.Diagnostic())
		return
	}
	// The LLM authors the outbound text, so the never-auto patterns screen the
	// submitted action too — the LLM can never smuggle an irreversible
	// operation past the never-auto screen (FR-015). A noop has no outbound text to
	// screen.
	if !isNoop {
		if hit, matched := allow.Match(s.AgentType, llmDec.Action); matched {
			reject(domain.ReasonNeverAutoMatch, "LLM action: "+hit.Diagnostic())
			return
		}
		if why := d.actionRefused(s.AgentType, llmDec.Action); why != "" {
			reject(domain.ReasonNeverAutoMatch, "LLM action: "+why)
			return
		}
	}
	// The heuristic screens the situation's actionable region plus the
	// outbound text the LLM authored (which is what would actually be sent).
	if hit, sus := allow.SuspectedIrreversible(s.AgentType, scan); sus {
		reject(domain.ReasonSuspectedIrrevers, hit.Diagnostic())
		return
	}
	if !isNoop {
		if hit, sus := allow.SuspectedIrreversible(s.AgentType, llmDec.Action); sus {
			reject(domain.ReasonSuspectedIrrevers, "LLM action: "+hit.Diagnostic())
			return
		}
	}
	rate, err := d.opt.Store.GetAgentRate(ctx, s.AgentID)
	if err != nil {
		reject(domain.ReasonPersistenceFailed, err.Error())
		return
	}
	// No consecutive-ceiling exemption here either: the exemption exists for an
	// unattended idle task hand-out, and those go through the pre-delivery task
	// review (tasklistreview.go), never this ordinary-consult promotion.
	if ok, reason := domain.CheckRate(*rate, now, domain.RateLimits{
		MaxConsecutive: cfg.Limits.MaxConsecutiveAutoPrompts,
		MaxPerMinute:   cfg.Limits.MaxAutoPromptsPerMinute,
		Inert:          d.limitsInert(ctx, cfg),
	}, false); !ok {
		reject(reason, "at LLM promotion")
		return
	}
	// Choice sanity. Multi-question forms expect one token per answer step —
	// a mismatched length must never be partially
	// delivered. Single menus require the chosen option to exist in the
	// offered set. A noop is never an offered option; it deliberately
	// bypasses both checks.
	answerCount := s.EffectiveAnswerCount()
	if s.Type == domain.SituationChoice && answerCount > 1 && !isNoop {
		if seq, ok := domain.ParseDigitSeries(llmDec.Action); !ok || len(seq) != answerCount {
			detail := fmt.Sprintf("multi-question form expects a series of %d answer tokens, got %q", answerCount, llmDec.Action)
			if s.MCQKind != domain.MCQCodexQuestions {
				detail = fmt.Sprintf("multi-tab form expects a series of %d digits (e.g. \"1 2 3 2 1\"), got %q", answerCount, llmDec.Action)
			}
			reject(domain.ReasonUnfamiliarOptions,
				detail)
			return
		}
	} else if s.Type == domain.SituationChoice && !isNoop && len(s.Options) > 0 {
		found := false
		// Folded comparison, like domain's own option-set check: an LLM writes
		// an apostrophe as ASCII where the agent renders U+2019, and rejecting
		// the right option over its typography is a false refusal.
		action, optionID := domain.FoldMenuText(llmDec.Action), domain.FoldMenuText(llmDec.OptionID)
		for _, o := range s.Options {
			folded := domain.FoldMenuText(o)
			if folded == "" {
				continue
			}
			if folded == action || (optionID != "" && folded == optionID) {
				found = true
				break
			}
		}
		if !found {
			reject(domain.ReasonUnfamiliarOptions, "LLM option not offered")
			return
		}
	}
	// A retry is an explicit request for another LLM opinion, not permission
	// to auto-act. Once all safety and option-validity checks pass, surface
	// that opinion as a fresh escalation regardless of confidence. This also
	// turns a high-confidence @noop into a reviewable "[no reply]" suggestion.
	if res.request.RetryAuditID != 0 {
		reject(domain.ReasonLLMRetry,
			fmt.Sprintf("operator-requested retry of audit #%d", res.request.RetryAuditID))
		return
	}
	// Confidence gate: auto-act only when the LLM's self-reported confidence
	// meets the operator's threshold. A missing score (-1) is below any
	// threshold >= 0, so it always escalates; the default threshold (85) auto-
	// acts only on a high-confidence score, and a threshold above 100 (e.g. 999)
	// never auto-acts. The reject closure surfaces the score ("llm confidence
	// N/100") on the escalation.
	if llmDec.ConfidentScore < cfg.LLM.AutoActConfidenceThreshold {
		reject(domain.ReasonLLMLowConfidence, "")
		return
	}
	history, err := d.opt.Store.DecisionsForSignature(ctx, res.sig.Signature, 50)
	if err != nil {
		reject(domain.ReasonPersistenceFailed, err.Error())
		return
	}
	// Exclude pre-reset decisions from the confidence the variance guard checks
	// and the score written to the audit row (id > the signature's floor).
	// Best-effort: a missing/failed state read just leaves full history in play.
	if res.sig.Signature != "" {
		if st, err := d.opt.Store.GetSignature(ctx, res.sig.Signature); err == nil && st != nil {
			history = domain.DecisionsSince(history, st.DecisionFloorID)
		}
	}
	// The variance guard compares the LLM's action to the signature's dominant
	// learned action. Declared-task reviews used to be exempted here — their
	// history is symbolic ("@next_task:declared") while the action was the
	// expanded task text, so the two never compared equal — but they no longer
	// reach this function at all (tasklistreview.go owns them), so the
	// exemption is gone with them.
	if conf := domain.Confidence(history, cfg.Learning.ConfirmationWeight); conf.TopAction != "" && conf.TopAction != llmDec.Action {
		reject(domain.ReasonVarianceGuard, "LLM contradicts history")
		return
	}

	// Both scores land on the auto-acted audit row: the computed 0-1 agreement
	// over this signature's history AND the LLM's self-reported 0-100 (>= 0
	// here — a lower score would have escalated at the gate above).
	computedConf := domain.Confidence(history, cfg.Learning.ConfirmationWeight).Score
	llmConf := llmDec.ConfidentScore

	if isNoop {
		// NoOp promotion: record and stand down — nothing is sent. The
		// staleness re-read is skipped on purpose: it exists solely to
		// prevent stale *injections*, a stale noop is harmless, and
		// rejecting it would recreate the very escalation noise the noop
		// resolves. Audit-before-act still applies (FR-024), and the final
		// lifecycle barrier prevents learning or rate advancement after disable.
		// A declined review sends nothing, so an auto-send pairing for this
		// agent is spent: holding it would withhold a still-pending task from
		// every other agent until the claim's TTL. The file was never touched,
		// so nothing is stranded.
		d.dropAutoTaskClaim(s.AgentID)
		executed := d.withAgentAutomation(ctx, s, res.sig, tr, "",
			computedConf, &llmConf, llmDec.CapturedOutput, llmDec.SessionID, now, func() {
				if _, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
					AgentID: s.AgentID, AgentType: s.AgentType, Signature: res.sig.Signature, Trigger: "llm-fallback",
					SituationType: s.Type, Action: "noop", Input: "",
					Confidence: computedConf, LLMConfidence: &llmConf,
					Rationale: "LLM: " + llmDec.Rationale, LLMOutput: llmDec.CapturedOutput,
					LLMSessionID: res.request.SessionID,
					Status:       "auto", PaneExcerpt: truncateExcerpt(s.Content), CreatedAt: now,
				}); err != nil {
					slog.Error("audit write failed; blocking LLM noop (FR-024)", "error", err)
					d.notify(ctx, "Herd Auto Prompter: persistence failure",
						"An LLM-derived no-op was blocked because its audit record could not be written.")
					return
				}
				if err := d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "accepted"); err != nil {
					slog.Error("llm decision status update failed", "error", err)
				}
				if _, err := d.opt.Store.RecordDecision(ctx, domain.DecisionRecord{
					Signature: res.sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
					ChosenAction: domain.ActionNoop, Source: domain.SourceLLM, CreatedAt: now,
				}); err != nil {
					slog.Error("decision record write failed", "error", err)
				}
				d.ensureSignatureRow(ctx, res.sig.Signature, s.Type, s.AgentType, now)
				// The runaway counter still advances (D3): a self-flapping agent
				// must not consult-and-noop silently forever. lastAutoSend stays
				// untouched (nothing was sent); lastAutoNoop is stamped so a
				// self-resuming flap does not reset that counter.
				if rate2, err := d.opt.Store.GetAgentRate(ctx, s.AgentID); err == nil {
					updated := domain.RegisterAutoPrompt(*rate2, now)
					updated.AgentID = s.AgentID
					if err := d.opt.Store.UpdateAgentRate(ctx, updated); err != nil {
						slog.Error("agent rate update failed", "error", err)
					}
				}
				d.mu.Lock()
				d.lastAutoNoop[s.AgentID] = now
				d.mu.Unlock()
				slog.Info("LLM noop accepted: no reply sent", "agent", s.AgentID)
			})
		if !executed {
			if err := d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "rejected"); err != nil {
				slog.Error("llm decision status update failed", "error", err)
			}
		}
		return
	}

	// Staleness re-check: the consultation took up to the LLM timeout, so
	// re-read the pane and verify the same situation is still showing —
	// never inject a stale answer into a pane that moved on. Use the visible
	// screen: the consuming "recent" delta was already drained by the
	// classification read, so it would read empty and falsely reject.
	_, _, cls := d.snapshot()
	pane, err := d.readVisible(ctx, s.PaneID, d.opt.PaneReadLines)
	if err != nil {
		reject(domain.ReasonHerdrUnreachable, "pane re-read failed: "+err.Error())
		return
	}
	current := cls.Classify(s.AgentType, s.Status, pane)
	current.AgentID, current.PaneID, current.WorkspaceID = s.AgentID, s.PaneID, s.WorkspaceID
	current.Status = s.Status
	// A situation that did not hold still has two shapes, and only one of them
	// is the operator's business: the prompt CHANGED into something else (ask
	// them), or it is simply GONE — answered by hand, or the agent moved on
	// while the consult ran (record it and move on). Escalating the second is
	// how the queue fills with prompts that exist on no screen, and an operator
	// who opens two of those stops opening the rest.
	staleReject := func(why string) {
		if domain.ConsultTargetGone(s.AgentType, current, pane) {
			rejectAs(domain.ReasonLLMNoSubmit, why+"; the prompt is no longer on screen",
				domain.ReasonAutoDismissStale)
			return
		}
		rejectAs(domain.ReasonLLMNoSubmit, why, "")
	}
	if s.EffectiveAnswerCount() > 1 {
		// Multi-tab situations carry the swept AGGREGATE as content, which
		// never hashes equal to any single frame: staleness here means the
		// form is gone, reshaped, or REPLACED — a different form with the
		// same tab count (consults take minutes) must never receive this
		// series, so the first question is compared verbatim too.
		form, ok := domain.ParseMCQForm(s.AgentType, pane)
		if !ok || form.Kind != s.MCQKind || form.AnswerCount != s.EffectiveAnswerCount() ||
			domain.ExtractAgentMCQForm(s.MCQKind, pane) != domain.FirstMCQQuestion(s.Content) {
			// Routed through staleReject so all three staleness exits behave
			// alike, but the "gone" answer is currently unreachable HERE: this
			// branch needs EffectiveAnswerCount() > 1, which is never set on an
			// agy situation (see domain.AgyMCQForm), and for claude/codex
			// ConsultTargetGone answers false by construction. It escalates
			// today; it is wired this way so a future widening cannot forget it.
			staleReject("stale: form changed during consult")
			return
		}
	} else if current.Type != s.Type {
		// The situation type is folded into the signature, so the hash compare
		// below covered a type flip implicitly; the jitter-tolerant compare it
		// now uses works on salients alone and cannot see one, so assert it
		// explicitly (the action-review path does the same).
		staleReject("stale: situation changed during consult")
		return
	} else {
		// Compare raw content hashes: the staged signature may have been
		// semantically remapped onto another key, but Raw always reflects
		// the pane content as read, so equal Raw means the pane did not
		// move on. A large pane-tail salient (idle, task hand-outs, verbless
		// approvals) may additionally have drifted by up to
		// staleDeferredSendJitterPercent while the consult ran — status-line repaint
		// is not the pane moving on (see domain.SignatureHeldStill).
		freshSig := domain.ComputeSignatureN(current, cfg.Embedding.PaneSalientChars)
		if !domain.SignatureHeldStill(res.sig, freshSig, staleDeferredSendJitterPercent) {
			staleReject("stale: situation changed during consult")
			return
		}
		if freshSig.Raw != res.sig.Raw {
			// The safety screens above ran on the PRE-consult content. Under
			// exact-hash equality that also screened what is on screen now; a
			// tolerated drift means the pane carries text nothing has screened,
			// so re-screen it exactly as the action-review path does before
			// letting a keystroke land on it.
			if hit, matched := allow.Match(s.AgentType,
				domain.IrreversibleScanContent(current, "")); matched {
				reject(domain.ReasonNeverAutoMatch, hit.Diagnostic()+" (at post-consult re-read)")
				return
			}
			if hit, sus := allow.SuspectedIrreversible(s.AgentType,
				domain.IrreversibleScanContent(current, "")); sus {
				reject(domain.ReasonSuspectedIrrevers, hit.Diagnostic()+" (at post-consult re-read)")
				return
			}
			slog.Info("pane drifted within the jitter tolerance during consult; proceeding",
				"agent", s.AgentID, "jitter_percent", staleDeferredSendJitterPercent)
		}
	}

	// Same numbered-menu mapping as the learned act path: deliver the digit
	// for approval/choice, the literal reply otherwise. Multi-tab forms take
	// the validated digit series, one keystroke per tab — off the main loop
	// (the keystrokes take seconds) and mutually exclusive with any sweep.
	// `pane` is the visible re-read verified current just above.
	if s.Type == domain.SituationChoice && s.EffectiveAnswerCount() > 1 {
		ks, ok := d.opt.Herdr.(ports.KeystrokeSender)
		if !ok {
			reject(domain.ReasonHerdrUnreachable,
				"herdr adapter cannot send keystrokes; multi-tab answer needs them")
			return
		}
		if !d.acquirePane(s.AgentID) {
			reject(domain.ReasonPaneBusy,
				"another pane interaction is in flight for this agent; not delivering concurrently")
			return
		}
		groups, _ := domain.ParseTabSelections(llmDec.Action)
		d.deliverSeriesLLM(ctx, ks, s, res.sig, tr, llmDec, groups,
			computedConf, &llmConf, now)
		return
	}
	// A folder-trust prompt is never answered by an LLM: trusting lets the agent
	// read, edit and execute there (and applies Claude's folder settings without
	// asking). `pane` is the visible re-read, so this also catches a prompt that
	// appeared after the consult was asked. Ahead of the agy keyed deliverer
	// below. Escalated WITHOUT the LLM's answer as a suggestion — reject() would
	// attach it, and the operator decides this row by naming a row, not by one key.
	if p, ok := domain.FolderTrustSituation(domain.Situation{
		Type: domain.SituationApproval, AgentType: s.AgentType, Content: pane}); ok {
		d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "rejected")
		d.escalate(ctx, s, res.sig, domain.Decision{
			Action: domain.ActionEscalate, Reason: domain.ReasonFolderTrust,
			Rationale: p.Summary(""),
		}.WithLLMSession(res.request.SessionID), tr, now)
		return
	}
	// Claude's remote-environment picker takes the adaptive keystroke
	// deliverer for the same reason as the act path: its commit protocol is
	// per-build, so a blind digit + Enter send could no-op or double-commit.
	// The freshness gate above only proves SOME picker is standing (the
	// approval salient is verb-only); the deliverer's live label→digit
	// mapping is what rejects a swapped environment list. Without keystroke
	// support this fails closed to escalation, like the multi-tab branch —
	// the generic send below could commit whatever the caret rests on.
	if s.Type == domain.SituationApproval && strings.EqualFold(s.AgentType, "claude") {
		if _, isRemoteEnv := domain.ClaudeRemoteEnvForm(pane); isRemoteEnv {
			ks, ok := d.opt.Herdr.(ports.KeystrokeSender)
			if !ok {
				reject(domain.ReasonHerdrUnreachable,
					"herdr adapter cannot send keystrokes; the remote-environment picker needs them")
				return
			}
			if !d.acquirePane(s.AgentID) {
				reject(domain.ReasonPaneBusy,
					"another pane interaction is in flight for this agent; not delivering concurrently")
				return
			}
			d.deliverRemoteEnvLLM(ctx, ks, s, res.sig, tr, llmDec, computedConf, &llmConf, now)
			return
		}
	}
	// An LLM answer that matches no option on the live menu fails closed for the
	// same reason the rule path does: the generic send below would type it
	// literally and its Enter would commit the caret's option, so a model that
	// paraphrased a label would silently pick the first one. `pane` is the
	// visible re-read verified current above, so this reads the options the
	// keystroke would actually land on. There is already an option-set check for
	// choice situations further up; this covers approvals and any drift between
	// the consult snapshot and the live screen.
	// agy's approvals and questions take keys (see act). The type that decides
	// is current's — the visible re-read verified above — not the consult-time
	// one: a digit must only be pressed into the form actually on screen.
	if domain.AgyFormSituation(current.Type, s.AgentType) {
		ks, ok := d.opt.Herdr.(ports.KeystrokeSender)
		if !ok {
			reject(domain.ReasonHerdrUnreachable,
				"herdr adapter cannot send keystrokes; agy forms need them")
			return
		}
		form, ok := domain.ParseAgyForm(pane)
		if !ok {
			reject(domain.ReasonLLMNoSubmit, "stale: no answerable agy form on screen")
			return
		}
		// Prefer the narrowest option that still grants the request. The LLM
		// picks agy's "and always allow…" row at confidence 98-99 on nearly
		// every approval, which pre-authorises a command PREFIX for the rest of
		// the conversation — every later command matching it then runs with no
		// prompt, so it never reaches a pane, a classifier or this screen again.
		//
		// Substituted BEFORE the answer is verified and before the audit row is
		// written inside deliverKeyedFormLLM, so what is recorded and learned is
		// what is actually typed. The rationale says so, or the audit would show
		// the LLM choosing an option it did not choose.
		if narrow, swapped := domain.NarrowestAgyApproval(form, llmDec.Action); swapped {
			slog.Info("agy approval: preferring the narrowest option over a scope-widening one",
				"agent", s.AgentID, "llm_chose", llmDec.Action, "sending", narrow)
			llmDec.Action = narrow
			llmDec.Rationale += " [hap: the LLM chose an option that would also allow future " +
				"commands; substituted the narrowest option that grants this one request]"
		}
		if _, err := domain.AgyAnswerKey(form, llmDec.Action); err != nil {
			reject(agyAnswerRefusalReason(err), "LLM answer: "+err.Error())
			return
		}
		if !d.acquirePane(s.AgentID) {
			reject(domain.ReasonPaneBusy,
				"another pane interaction is in flight for this agent; not delivering concurrently")
			return
		}
		d.deliverAgyFormLLM(ctx, ks, s, res.sig, tr, llmDec, computedConf, &llmConf, now)
		return
	}
	// Any other LLM answer to agy is typed into its composer, so the composer
	// must be proven empty on the same visible re-read (see AgyComposerReady).
	if domain.IsAgy(s.AgentType) && !domain.AgyComposerReady(pane) {
		reject(domain.ReasonLLMNoSubmit, "stale: agy's composer is not ready for a message")
		return
	}
	// And a human at the composer, whatever the agent type. This is the same
	// question the line above asks agy, asked of everyone: an idle-typed row
	// promoted to a send types free text into the composer, which is exactly
	// where an operator's half-written message would be (#526). `pane` is the
	// visible re-read verified current above, so this costs no extra round trip.
	if typing, known := domain.OperatorTyping(s.AgentType, pane); known && typing {
		reject(domain.ReasonLLMNoSubmit, "stale: an operator has a draft in the composer")
		return
	}
	if !domain.AnswersAPrompt(s.Type) && strings.EqualFold(s.AgentType, "claude") &&
		domain.ClaudeQuestionStanding(pane) {
		reject(domain.ReasonLLMNoSubmit, "stale: Claude is asking a question on screen")
		return
	}
	if domain.UnmatchedMenuReply(s.Type, s.AgentType, pane, llmDec.Action) {
		reject(domain.ReasonUnfamiliarOptions,
			"LLM answer matches none of the offered options: "+llmDec.Action)
		return
	}
	sendText, menuDigit := domain.DeliverOutbound(s.Type, s.AgentType, pane, llmDec.Action)
	if d.claudeMenuPaneBusy(s.Type, s.AgentType, s.AgentID, menuDigit) {
		reject(domain.ReasonPaneBusy,
			"another pane interaction is in flight for this agent; not delivering concurrently")
		return
	}

	executed := d.withAgentAutomation(ctx, s, res.sig, tr, llmDec.Action,
		computedConf, &llmConf, llmDec.CapturedOutput, llmDec.SessionID, now, func() {
			auditID, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
				AgentID: s.AgentID, AgentType: s.AgentType, Trigger: "llm-fallback",
				SituationType: s.Type, Action: domain.AuditActionAutoPrefix + llmDec.Action, Input: llmDec.Action,
				Confidence: computedConf, LLMConfidence: &llmConf,
				Rationale: "LLM: " + llmDec.Rationale, LLMOutput: llmDec.CapturedOutput,
				LLMSessionID: res.request.SessionID,
				Status:       "auto", PaneExcerpt: truncateExcerpt(s.Content), CreatedAt: now,
			}.WithSignatureBaseline(res.sig))
			if err != nil {
				slog.Error("audit write failed; blocking LLM action (FR-024)", "error", err)
				d.notify(ctx, "Herd Auto Prompter: persistence failure",
					"An LLM-derived action was blocked because its audit record could not be written.")
				return
			}
			press, err := d.sendReply(ctx, s, menuDigit, s.Content, sendText)
			if isClaudeMenuMoved(err) {
				d.dropAutoTaskClaim(s.AgentID)
				d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "expired")
				d.claudeMenuMoved(ctx, s, tr, auditID)
				return
			}
			if err != nil {
				// Release any pairing this agent holds so no other agent is
				// denied the item until the claim's TTL (the rule path does
				// this centrally in deliverAutonomous).
				d.dropAutoTaskClaim(s.AgentID)
				d.opt.Store.UpdateAuditStatus(ctx, auditID, "escalated")
				d.notify(ctx, "Herd Auto Prompter: action delivery failed", err.Error())
				return
			}
			d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "accepted")
			d.opt.Store.RecordDecision(ctx, domain.DecisionRecord{
				Signature: res.sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
				ChosenAction: d.llmLearnedAction(llmDec),
				Source:       domain.SourceLLM, CreatedAt: now,
			})
			d.ensureSignatureRow(ctx, res.sig.Signature, s.Type, s.AgentType, now)
			// No checklist item is ever consumed here: a declared-task send goes
			// through the pre-delivery review (tasklistreview.go), which reserves
			// inside its own critical section. An ordinary consult answers the
			// pane, so it is never an unattended task hand-out.
			d.advanceAutoPromptRate(ctx, s.AgentID, false, now)
			d.mu.Lock()
			d.lastAutoSend[s.AgentID] = now
			d.mu.Unlock()
			slog.Info("LLM decision promoted and delivered", "agent", s.AgentID, "action", llmDec.Action)
			d.armAfterSend(press, s, auditID, verifyunblock.Params{
				PaneID: s.PaneID, AgentID: s.AgentID, AgentType: s.AgentType,
				Signature: res.sig.Signature, Input: llmDec.Action, Excerpt: s.Content, SituationType: s.Type,
			})
		})
	if !executed {
		// The lifecycle barrier refused (the agent was disabled between the
		// decision and its execution): nothing reached the pane, so release the
		// pairing — as deliverAutonomous does on the rule path — or the task
		// stays promised to an agent that never got it.
		d.dropAutoTaskClaim(s.AgentID)
		d.opt.Store.UpdateLLMDecisionStatus(ctx, llmDec.ID, "rejected")
	}
}

// ensureSignatureRow makes an LLM-learned signature addressable: every
// recorded decision gets a signatures state row, so `hap signatures
// list/delete/reset` and the escalation rule line can reach it (#175).
// EnsureSignature is a single atomic INSERT OR IGNORE, so an existing row is
// never touched (a below-threshold consult on an already learned rule lands
// here too — its mode/confirmations/floor must survive, including against a
// concurrent correction writer). DecisionFloorID starts 0 so LLM decisions
// keep counting toward the plurality until the operator first speaks;
// applyCorrection floors them out at that point. Errors only log: the
// decision and audit are already durable, and a failed visibility write must
// not reject an accepted LLM decision (fail-safe daemon path).
func (d *Daemon) ensureSignatureRow(ctx context.Context, signature string,
	situationType domain.SituationType, agentType string, now time.Time) {
	// DecayAnchor rides along for stores that take the whole state; the SQL
	// store starts a new row's decay clock at UpdatedAt itself, and leaves an
	// existing row's alone — an LLM answer never renews a rule
	// (domain.RestartDecay).
	if err := d.opt.Store.EnsureSignature(ctx, domain.SignatureState{
		Signature: signature, SituationType: situationType,
		AgentType: agentType, Mode: domain.ModeShadow, UpdatedAt: now, DecayAnchor: now,
	}); err != nil {
		slog.Error("signature row write failed", "signature", signature, "error", err)
	}
}

// processCorrections consumes front-end-written correction records and
// re-derives the affected signature's learning state — front-ends never
// write hot-path rows (FR-007, Solution §Concurrency).
func (d *Daemon) processCorrections(ctx context.Context) {
	cfg, _, _ := d.snapshot()
	corrections, err := d.opt.Store.UnprocessedCorrections(ctx)
	if err != nil {
		slog.Error("reading corrections failed", "error", err)
		return
	}
	for _, c := range corrections {
		eff, err := d.applyCorrection(ctx, cfg, c)
		if err != nil {
			slog.Error("applying correction failed", "correction", c.ID, "error", err)
			continue
		}
		if err := d.opt.Store.MarkCorrectionProcessed(ctx, c.ID); err != nil {
			// Stop the batch: re-applying this correction on the next sweep
			// would double-record decisions and inflate confidence.
			slog.Error("marking correction processed failed; aborting batch", "correction", c.ID, "error", err)
			return
		}
		// Arm the post-action self-check only after the correction is committed,
		// so a correction retried on a transient error never arms it twice.
		if eff.arm != nil {
			d.scheduleUnblockCheck(*eff.arm)
		}
		// Same discipline for the learn-from-correction run: it spawns a CLI
		// that edits a file in the agent's project, so it must fire exactly once
		// per committed correction.
		if eff.learn != nil {
			d.learnFromUser(ctx, *eff.learn)
		}
	}
}

// processLLMRetries drains operator-queued LLM-retry requests: for each, it
// re-drives a fresh consult on the escalation's agent by re-injecting an
// attention transition for the agent's LIVE pane (the normal
// read→classify→decide→consult pipeline). Terminal outcomes are marked
// processed; transient store/Herdr failures stay queued for the next sweep.
func (d *Daemon) processLLMRetries(ctx context.Context) {
	retries, err := d.opt.Store.UnprocessedLLMRetries(ctx)
	if err != nil {
		slog.Error("reading llm retries failed", "error", err)
		return
	}
	for _, r := range retries {
		if !d.applyLLMRetry(ctx, r) {
			continue
		}
		if err := d.opt.Store.MarkLLMRetryProcessed(ctx, r.ID); err != nil {
			// A duplicate on the next sweep only re-injects a coalesced
			// capture and re-hits the pending-consult guard — harmless, so
			// log and keep draining rather than aborting the batch.
			slog.Error("marking llm retry processed failed", "retry", r.ID, "error", err)
		}
	}
}

// applyLLMRetry re-injects one retry request. It resolves the escalation's
// agent to its live pane and schedules an attention capture, guarding against
// stacking a retry onto a consult that is still running. The return value says
// whether the queue item reached a terminal outcome and may be marked
// processed; false preserves transient failures for the next sweep.
func (d *Daemon) applyLLMRetry(ctx context.Context, r domain.LLMRetry) bool {
	audit, err := d.opt.Store.GetAudit(ctx, r.AuditID)
	if err != nil {
		slog.Error("llm retry: reading audit failed", "retry", r.ID, "audit", r.AuditID, "error", err)
		return false
	}
	if audit == nil || audit.AgentID == "" {
		slog.Warn("llm retry: audit missing or has no agent", "retry", r.ID, "audit", r.AuditID)
		return true
	}
	agentID := audit.AgentID

	// A failed learn-from-correction run re-runs that CLI instead of re-driving
	// the consult pipeline. It shares this queue (and the `l` key) because it is
	// the same operator gesture — "that LLM call failed, run it again" — but
	// none of the machinery below applies: there is no escalation to retire, no
	// pane to re-read, and no consult to avoid stacking onto.
	if domain.IsRetryableLearnFailure(audit) {
		return d.applyLearnRetry(ctx, audit)
	}

	// Guard: never stack a retry onto a consult that is still in flight for
	// this agent (a pending llm_requests row). The operator re-queues once it
	// resolves; expireStaleLLMWork clears an abandoned one after 2×timeout.
	if pending, err := d.opt.Store.HasPendingLLMConsult(ctx, agentID); err != nil {
		slog.Error("llm retry: pending-consult check failed", "agent", agentID, "error", err)
		return false
	} else if pending {
		slog.Info("llm retry skipped: consult already in flight", "agent", agentID)
		return true
	}

	// Resolve the agent to its current pane AND its live herdr state — retry
	// re-reads the LIVE screen, so the pane may differ from where the
	// escalation first fired. ListAgents reports the real agent_status, type,
	// and location; carry the WHOLE transition forward (like reconcileAttention)
	// so the recapture reflects herdr's current snapshot, never a fabricated one.
	agents, err := d.opt.Herdr.ListAgents(ctx)
	if err != nil {
		slog.Error("llm retry: listing agents failed", "agent", agentID, "error", err)
		return false
	}
	var live domain.AgentTransition
	var found bool
	for _, a := range agents {
		if a.AgentID == agentID {
			live, found = a, true
			break
		}
	}
	if !found {
		slog.Info("llm retry: agent no longer present", "agent", agentID)
		label := agentID
		if name, nerr := d.opt.Store.EnsureAgentName(ctx, agentID); nerr == nil && name != "" {
			label = fmt.Sprintf("%s (%s)", name, agentID)
		}
		d.notify(ctx, "Herd Auto Prompter: retry skipped",
			fmt.Sprintf("Agent %s is no longer present — cannot re-invoke the LLM.", label))
		return true
	}

	// The retry is now accepted: its consult is not competing with an
	// in-flight one and its agent still has a live pane. Retire the source
	// escalation before scheduling the recapture. This removes the stale
	// failure from the pending list and prevents the duplicate check from
	// mistaking the explicitly requested retry for a duplicate of itself.
	// A retry failure writes a fresh retryable escalation; a successful LLM
	// result writes a fresh llm_retry escalation for operator review.
	retired, err := d.opt.Store.RetireEscalationForRetry(ctx, r.AuditID)
	if err != nil {
		slog.Error("llm retry: retiring source escalation failed",
			"retry", r.ID, "audit", r.AuditID, "agent", agentID, "error", err)
		return false
	}
	if !retired {
		slog.Info("llm retry skipped: source escalation no longer pending",
			"retry", r.ID, "audit", r.AuditID, "agent", agentID)
		return true
	}
	live.RetryAuditID = r.AuditID

	// Re-drive the attention pipeline with the live transition. scheduleCapture
	// fires unconditionally (it re-enters via delayedTr → handleAttention, not
	// handleTransition, so the status does not gate the capture), re-reads the
	// pane, and re-derives every gate at fire time — re-consulting when the live
	// pane still needs help. Forwarding herdr's real status/type/location (vs a
	// fabricated "blocked") keeps the trigger honest and lets the Claude
	// structural detectors and signature lookup see the correct agent type. This
	// also carries an idle task-generation retry correctly: the live status is
	// idle, so the pane re-classifies as idle and re-enters the generate-task
	// path (and if the agent has since started working, it is no longer idle and
	// no stale suggestion is regenerated). scheduleCapture coalesces per pane, so
	// rapid double-retries collapse into one capture.
	slog.Info("llm retry: source escalation retired; re-driving consult",
		"retry", r.ID, "audit", r.AuditID, "agent", agentID,
		"pane", live.PaneID, "status", live.Status)
	d.scheduleCapture(ctx, live)
	return true
}

// applyCorrection re-derives the affected signature's learning state from one
// operator correction. When the correction was DELIVERED to the agent
// (c.Sent), it returns the params to arm the post-action unblock self-check;
// the caller arms it only after the correction is committed (see
// processCorrections), so a correction retried on a transient error never arms
// the check twice.
func (d *Daemon) applyCorrection(ctx context.Context, cfg config.Config, c domain.CorrectionRecord) (correctionEffects, error) {
	var eff correctionEffects
	audit, err := d.opt.Store.GetAudit(ctx, c.AuditID)
	if err != nil {
		return eff, err
	}
	if audit == nil {
		return eff, fmt.Errorf("correction %d references missing audit %d", c.ID, c.AuditID)
	}
	now := d.opt.Clock.Now()

	// The operator responded: this is human interaction for the runaway
	// guard (FR-019) regardless of confirm/correct semantics.
	if audit.AgentID != "" {
		d.registerHumanInteraction(ctx, audit.AgentID)
	}

	// A delivered correction (c.Sent) arms the post-action self-check so a
	// still-blocked agent surfaces a delivery_failed audit row, exactly as the
	// daemon's own autonomous sends do. (AgentID is the pane id.) The params
	// are returned rather than armed here so the caller arms once, after commit.
	if c.Sent && audit.AgentID != "" {
		eff.arm = &verifyunblock.Params{
			PaneID: audit.AgentID, AgentID: audit.AgentID, AgentType: audit.AgentType,
			Signature: audit.Signature, Input: c.CorrectedAction, Excerpt: audit.PaneExcerpt,
			SituationType: audit.SituationType,
		}
	}

	if audit.Signature == "" {
		// Nothing learnable (e.g. a herdr-unreachable escalation, which never
		// classified a screen). The learn-from-user run is skipped for the same
		// reason: with no signature there was no situation, so there is nothing
		// to have been wrong ABOUT. Note this is not about an absent
		// SUGGESTION — a suggestion-less escalation still teaches (see
		// domain.NoSuggestionText).
		return eff, d.markCorrectionResolved(ctx, c)
	}

	history, err := d.opt.Store.DecisionsForSignature(ctx, audit.Signature, 50)
	if err != nil {
		return eff, err
	}

	state, err := d.opt.Store.GetSignature(ctx, audit.Signature)
	if err != nil {
		return eff, err
	}
	if state == nil {
		state = &domain.SignatureState{
			Signature: audit.Signature, SituationType: audit.SituationType,
			AgentType: agentTypeOf(history, audit), Mode: domain.ModeShadow,
		}
	} else if state.AgentType == "" || state.AgentType == "unknown" {
		// Heal rules learned before the audit carried an agent type.
		if at := agentTypeOf(history, audit); at != "unknown" {
			state.AgentType = at
		}
	}

	// A rule begins when the OPERATOR first speaks, so it starts on a clean
	// slate: floor out every decision that predates this one. The trigger is
	// "no operator/rule evidence since the rule's last (re)birth" — NOT state
	// row absence, because LLM decisions now create their own shadow row for
	// CLI addressability (#175), so the row can exist while every decision is
	// still SourceLLM. The evidence is checked over the POST-FLOOR slice of
	// the same capped window that confidence and graduation consume, on
	// purpose, so the floor decision and the score it protects always see
	// the same rows:
	//   - post-floor, not full-window: a reset rule's pre-reset operator rows
	//     are "no evidence yet" by definition (the reset floored them), so
	//     post-reset LLM guesses still get floored when the operator first
	//     speaks again instead of polluting the re-earning score;
	//   - capped, not unbounded: operator rows older than the read window
	//     contribute nothing to confidence/graduation anywhere (every reader
	//     caps at 50, and recency decay zeroes them long before that), so
	//     when 50+ LLM guesses have buried old operator rows, advancing the
	//     floor discards exactly the in-window guesses — an unbounded check
	//     would instead keep that contradictory noise in the live window and
	//     pin the rule under the variance guard.
	// Flooring only a purely-LLM slice means this can only ever discard the
	// LLM's own guesses — never operator evidence that still counts.
	// (Modulo one narrow window: the decision below and the state row are
	// written without a shared transaction, so a crash between them orphans
	// an operator decision that the next correction floors out. Harmless —
	// that rule restarts at 1.00, which is what this wants anyway.)
	//
	// Those guesses are not agreement about anything: an LLM that answered
	// the same situation six different ways would otherwise hand its brand
	// new rule a contradictory history it never earned, scoring it below the
	// variance-guard floor and pinning it there — visibly inconsistent, since
	// the operator has agreed with it exactly once and never disagreed. The
	// rows are KEPT (the floor only hides them from confidence/graduation),
	// so history and audit stay intact.
	//
	// history is read BEFORE the operator's decision is recorded below, so
	// history[0] is the newest PRE-EXISTING decision: the new one lands above
	// the floor and counts, giving the fresh rule 1.00 over its single
	// operator decision. (Contrast ResetGraduation, which floors the newest
	// decision INCLUDING itself — a reset has no evidence yet and reads "-".)
	if len(history) > 0 &&
		!domain.HasOperatorEvidence(domain.DecisionsSince(history, state.DecisionFloorID)) &&
		history[0].ID > state.DecisionFloorID {
		state.DecisionFloorID = history[0].ID
	}

	// Confidence/graduation see only post-reset decisions (id > the floor); the
	// full history above still feeds agent-type healing.
	prior := domain.Confidence(domain.DecisionsSince(history, state.DecisionFloorID), cfg.Learning.ConfirmationWeight)

	// Was this a confirmation of the suggested/learned action, or a
	// correction to something else?
	suggested := suggestionAction(audit)
	isConfirmation := suggested != "" && c.CorrectedAction == suggested

	// Record the operator's decision (corrections count in the recency
	// window; FR-007).
	if _, err := d.opt.Store.RecordDecision(ctx, domain.DecisionRecord{
		Signature: audit.Signature, SituationType: audit.SituationType,
		AgentType: state.AgentType, ChosenAction: c.CorrectedAction,
		Source: domain.SourceOperator, IsCorrection: !isConfirmation, CreatedAt: now,
	}); err != nil {
		return eff, err
	}

	// Permanent graduation (revised FR-007) is enforced inside
	// ObserveConfirmation, which freezes a graduated rule's count outright — so
	// both paths below can call it unconditionally. Do NOT reintroduce an
	// `audit.Status == "auto"` guard here: that proxy does not mean "a graduated
	// rule acted". It also matches an LLM auto-act on a signature with no rule
	// at all, and an auto row from before a reset — in both cases skipping
	// ObserveConfirmation stranded the streak at 0, so the rule could never
	// (re-)graduate no matter how often the operator confirmed it.
	newState := *state
	if isConfirmation {
		consistent := prior.TopAction == "" || prior.TopAction == c.CorrectedAction
		newState = domain.ObserveConfirmation(newState, consistent)
	} else {
		// Correcting a shadow suggestion: the corrected action starts its
		// own streak.
		newState = domain.ObserveConfirmation(newState, prior.TopAction == c.CorrectedAction)
	}

	refreshed, err := d.opt.Store.DecisionsForSignature(ctx, audit.Signature, 50)
	if err != nil {
		return eff, err
	}
	conf := domain.Confidence(domain.DecisionsSince(refreshed, newState.DecisionFloorID), cfg.Learning.ConfirmationWeight)
	newState.CachedConfidence = conf.Score
	newState.UpdatedAt = now
	// The operator has just spoken about this rule — confirmed its answer or
	// corrected it — so its decay clock restarts. This is the renewal aging
	// exists to ask for, and it is why the graduation gate below reads the RAW
	// agreement (domain.Confidence) rather than an aged LiveConfidence: as of
	// this write the rule has no age to take anything off.
	newState = domain.RestartDecay(newState, now)
	newState = domain.MaybeGraduate(newState, conf.Score,
		confidenceThresholds(cfg).ForType(audit.SituationType), cfg.Learning.GraduationN)

	if err := d.opt.Store.UpsertSignature(ctx, newState); err != nil {
		return eff, err
	}

	// Error corrections clear the retry counter (FR-014).
	if audit.SituationType == domain.SituationError {
		d.opt.Store.ResetErrorRetry(ctx, audit.Signature)
	}

	// Correction lineage in the audit trail (DR-005).
	d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: audit.AgentID, AgentType: state.AgentType, Signature: audit.Signature,
		Trigger:       domain.TriggerOperatorCorrection,
		SituationType: audit.SituationType, Action: "corrected:" + c.CorrectedAction,
		Input: c.CorrectedAction, Rationale: map[bool]string{true: domain.RationaleOperatorConfirmed, false: domain.RationaleOperatorCorrected}[isConfirmation],
		CorrectsAuditID: c.AuditID, Status: "resolved", Actor: c.Author, CreatedAt: now,
	})

	// A real CORRECTION (not a confirmation) is the one thing worth teaching the
	// agent about itself. The request is returned rather than run here so the
	// caller fires it only after the correction is committed — a correction
	// retried on a transient store error must not spawn the CLI twice.
	// Confirmations are skipped on purpose: hap was right, so there is no lesson.
	//
	// Two exclusions, both load-bearing rather than cosmetic:
	//
	// A POST-HOC correction is excluded (learnableCorrectionStatus). The TUI's
	// `c` key on the AUDIT tab records a correction against an arbitrarily old,
	// already-resolved row, and this run spawns a file-editing CLI in the cwd of
	// whatever pane currently answers to audit.AgentID. herdr recycles pane ids
	// and an AuditRecord carries no terminal_id, so on an old row that cwd can
	// belong to an entirely different agent — and the adapter's live-directory
	// check cannot catch it, because the wrong directory exists. The lesson
	// would land in a stranger's project. A contemporaneous escalation has no
	// such gap, which is also exactly what the feature was asked for.
	//
	// A generated-task escalation is excluded too. Confirming one records
	// CorrectedAction = ActionNextDeclaredTask against a Suggestion of
	// "LLM suggested task: …", so it never compares equal and every ACCEPTED
	// task suggestion would read as a correction here. Worse, it is not an
	// answer to anything on the screen — the operator approved a checklist edit
	// — so the CLI would be told "you were about to answer <a task list> and the
	// user corrected it to @next_task:declared", a lesson about hap's sentinels.
	if !isConfirmation && audit.AgentID != "" &&
		learnableCorrectionStatus(audit.Status) &&
		!strings.HasPrefix(audit.Suggestion, domain.SuggestTaskPrefix) {
		eff.learn = &domain.LearnRequest{
			AgentType:     state.AgentType,
			AgentID:       audit.AgentID,
			SituationType: audit.SituationType,
			PaneExcerpt:   audit.PaneExcerpt,
			Suggestion:    suggested,
			Correction:    c.CorrectedAction,
		}
	}
	return eff, d.markCorrectionResolved(ctx, c)
}

// correctionEffects are the side effects one processed correction earns, to be
// triggered by the caller AFTER the correction is committed. Both are deferred
// for the same reason: a correction retried on a transient error would
// otherwise arm the self-check, or spawn the learn CLI, a second time.
type correctionEffects struct {
	// arm schedules the post-action unblock self-check; nil unless the
	// correction was actually delivered to the pane (c.Sent).
	arm *verifyunblock.Params
	// learn asks the agent to record a lesson in its own project memory; nil
	// unless the operator genuinely CORRECTED hap's suggestion. AgentName,
	// Cwd and SessionID are filled in by learnFromUser, off the main loop.
	learn *domain.LearnRequest
}

// expireStaleLLMWork marks dangling pending LLM decisions AND pending consult
// requests expired. Reclaiming stale requests is load-bearing for the retry
// guard: a consult whose outcome was never delivered (daemon restart/upgrade,
// cancelled context) would otherwise leave a "pending" llm_requests row that
// blocks every future retry for that agent forever.
func (d *Daemon) expireStaleLLMWork(ctx context.Context) {
	cfg, _, _ := d.snapshot()
	// The reclaim window must exceed the LONGEST work a pending llm_requests
	// row can represent: a consult (LLMTimeout) or an idle task generation
	// (GenerateTaskTimeout, which can be configured longer). Using only the
	// consult timeout would expire a still-running generation early, letting a
	// second idle event launch a concurrent generation (defeats the in-flight
	// guard in generateTask).
	longest := cfg.LLMTimeout()
	if gt := cfg.GenerateTaskTimeout(); gt > longest {
		longest = gt
	}
	cutoff := d.opt.Clock.Now().Add(-2 * longest)

	if _, err := d.opt.Store.ExpireStalePendingLLMRequests(ctx, cutoff); err != nil {
		slog.Error("expiring stale LLM requests failed", "error", err)
	}

	pending, err := d.opt.Store.PendingLLMDecisions(ctx)
	if err != nil {
		return
	}
	for _, p := range pending {
		if p.CreatedAt.Before(cutoff) {
			d.opt.Store.UpdateLLMDecisionStatus(ctx, p.ID, "expired")
		}
	}
}

func (d *Daemon) registerHumanInteraction(ctx context.Context, agentID string) {
	// The human owns the pane now: a pending reviewed send is moot, and so is
	// a signature re-rank for the screen they just answered.
	d.cancelPreDeliveryReviewExcept(ctx, agentID, "")
	d.cancelRerank(agentID)
	rate, err := d.opt.Store.GetAgentRate(ctx, agentID)
	if err != nil {
		return
	}
	updated := domain.RegisterHumanInteraction(*rate)
	updated.AgentID = agentID
	if err := d.opt.Store.UpdateAgentRate(ctx, updated); err != nil {
		slog.Error("resetting rate on human interaction failed", "error", err)
	}
}

// taskSourceMatch is the source-selection result shared by declaredTask
// (which builds the outbound prompt) and taskSourceSummary (which only needs
// the winning path + pending items for get_context).
type taskSourceMatch struct {
	src config.TaskSource
	// locator identifies THIS agent's list for the source. A source that
	// declares no file derives one per matched agent, so the same entry can
	// resolve differently for two agents.
	locator string
	// display is what {task_list_path} renders — a path locally, a URL
	// remotely. Never used for I/O.
	display string
	// remote reports that the list is not on this machine, which selects the
	// next-task template that never mentions --path.
	remote bool
	// index is the source's position in cfg.TaskSources, threaded from the
	// match walk for {task_source_index} — never recovered by comparing
	// entries, since duplicate sources are legal.
	index int
	data  []byte
}

// matchTaskSource walks cfg.TaskSources for a source matching the given
// agent/workspace selectors, preferring a source with real remaining work
// over one whose checklist is fully completed (a matched source with a fully
// completed list still resolves so a templated "all done" prompt or a
// completed-summary can be built; sources with a real remaining task take
// precedence over one that is done).
// sourceSelectsAgent reports whether BOTH of a task source's selectors — the
// agent selector (id / type / short name, "" = any) and the workspace selector
// (herdr workspace label with "*" wildcards, falling back to the raw id when
// no name resolves) — match this agent. It is the single definition shared by
// matchTaskSource and the auto-send-when-idle poll, so the two can never
// disagree about which agents a source owns.
func (d *Daemon) sourceSelectsAgent(ctx context.Context, src config.TaskSource,
	agentID, agentType, workspaceID, agentName string) bool {

	if !src.MatchesAgent(agentID, agentType, agentName) {
		return false
	}
	if src.Workspace == "" || src.Workspace == "*" {
		return true
	}
	// workspaceName caches the listing for workspaceCacheTTL, so resolving it
	// per source costs at most one herdr round-trip per sweep.
	target := d.workspaceName(ctx, workspaceID)
	if target == "" {
		target = workspaceID
	}
	return domain.MatchWorkspace(src.Workspace, target)
}

// matchTaskSource returns the source serving this agent. The third result is
// non-nil when a source SELECTED this agent but could not be resolved or read
// (the first such failure, naming the source's index and list), which callers
// must not confuse with "this agent has no task source" — the latter is what
// licenses inventing one.
func (d *Daemon) matchTaskSource(ctx context.Context, cfg config.Config, agentID, agentType, workspaceID, agentName string) (taskSourceMatch, bool, error) {
	var completed *taskSourceMatch
	var unusable error
	for i, src := range cfg.TaskSources {
		if !d.sourceSelectsAgent(ctx, src, agentID, agentType, workspaceID, agentName) {
			continue
		}
		res, err := d.resolveTaskSource(src, agentName)
		if err != nil {
			// Recorded as an UNUSABLE source, never as "no source matched".
			// The difference is load-bearing: "no source" falls through to LLM
			// task generation, so a misconfigured or briefly unreachable
			// provider would have hap INVENTING tasks for an agent whose real
			// list is full of pending work.
			slog.Warn("task source unresolvable", "agent", agentID, "error", err)
			if unusable == nil {
				unusable = fmt.Errorf("task source #%d: %w", i, err)
			}
			continue
		}
		data, err := d.opt.ReadTaskFile(res.Locator)
		if err != nil {
			slog.Warn("task source unreadable", "locator", res.Locator, "error", err)
			if unusable == nil {
				unusable = fmt.Errorf("task source #%d (%s): %w", i, res.Display, err)
			}
			continue
		}
		if domain.NextDeclaredTask(string(data)) != "" {
			return taskSourceMatch{src: src, locator: res.Locator, display: res.Display, remote: res.Remote, index: i, data: data}, true, nil
		}
		// Only a real checklist with every item checked counts as completed;
		// an empty or non-checklist file must not suppress tier-2 inference.
		if completed == nil && domain.HasChecklistItems(string(data)) {
			completed = &taskSourceMatch{src: src, locator: res.Locator, display: res.Display, remote: res.Remote, index: i, data: data}
		}
	}
	if completed != nil {
		return *completed, true, nil
	}
	return taskSourceMatch{}, false, unusable
}

// taskSummaryMaxRunes bounds the get_context preview of the next pending or
// in-progress task (short-field truncation, unlike the pane-excerpt-sized
// limits).
const taskSummaryMaxRunes = 200

// taskSourceSummaryFields is the get_context task_source surface: present
// whenever a [[task_sources]] entry matches, independent of situation type.
type taskSourceSummaryFields struct {
	path            string
	pendingCount    int
	nextPending     string
	inProgressCount int
	firstInProgress string
}

// taskPreview returns a truncated preview of the first item, or "" when
// items is empty — the shared rule for whether a get_context preview field
// is included at all.
func taskPreview(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return truncateRunes(items[0], taskSummaryMaxRunes)
}

// taskSourceSummary reports the get_context task_source surface for the
// given agent/workspace.
func (d *Daemon) taskSourceSummary(ctx context.Context, cfg config.Config, s domain.Situation, workspaceID, agentName string) (taskSourceSummaryFields, bool) {
	m, ok, _ := d.matchTaskSource(ctx, cfg, s.AgentID, s.AgentType, workspaceID, agentName)
	if !ok {
		return taskSourceSummaryFields{}, false
	}
	pending := domain.PendingDeclaredTasks(string(m.data))
	inProgress := domain.InProgressDeclaredTasks(string(m.data))
	return taskSourceSummaryFields{
		path:            m.display,
		pendingCount:    len(pending),
		nextPending:     taskPreview(pending),
		inProgressCount: len(inProgress),
		firstInProgress: taskPreview(inProgress),
	}, true
}

// declaredTask resolves the operator-declared next task for a transition.
// A task source's agent selector matches the agent/pane id, the agent type,
// or the agent's short name; the workspace selector matches the workspace's
// herdr name (label) with "*" wildcards, falling back to the raw workspace
// id when no name is resolvable. A matched source with a fully completed
// list still resolves (task content NoTaskContent, "none") so callers can
// tell "matched but exhausted" from "nothing matched" — the decision core
// (domain.Decide) never sends that templated "none" prompt, escalating or
// generating more tasks instead; sources with a real remaining task take
// precedence.
//
// One side effect, safe from every caller: when the agent holds an auto-send
// claim whose task is no longer pending, that claim is dead — it can never be
// honored again — so it is dropped here rather than lingering until its TTL and
// keeping the agent out of the next pairing. A LIVE claim is only read.
func (d *Daemon) declaredTask(ctx context.Context, cfg config.Config, tr domain.AgentTransition, agentName string) *domain.DeclaredTask {
	m, ok, _ := d.matchTaskSource(ctx, cfg, tr.AgentID, tr.AgentType, tr.WorkspaceID, agentName)
	if !ok {
		return nil
	}
	task := domain.NextDeclaredTask(string(m.data))
	// The idle poll may have assigned this agent a task further down the list
	// (a sibling agent was given the first one in the same sweep). Honor that
	// pairing when the claimed item is still pending in the matched source;
	// otherwise the claim is stale — drop it and resolve normally.
	if claim, ok := d.autoTaskClaimFor(tr.AgentID); ok && claim.sourcePath == canonicalTaskPath(m.locator) {
		if slices.Contains(domain.PendingDeclaredTasks(string(m.data)), claim.taskText) {
			task = claim.taskText
		} else {
			d.dropAutoTaskClaim(tr.AgentID)
		}
	}
	if task == "" {
		task = domain.NoTaskContent
	}
	// Resolve cwd only when the template references it (the common case does
	// not), keeping the main-loop `pane get` shell-out off the hot path.
	// Via TemplateOrDefault, so this asks the same question the frontend's
	// manual send does — the template that will actually render, default
	// included, not just the source's own field.
	cwd := ""
	if strings.Contains(domain.TemplateOrDefault(m.src.NextTaskTemplate), "{cwd}") {
		cwd = d.paneCwd(ctx, tr.PaneID)
	}
	return &domain.DeclaredTask{
		// Path is the DISPLAY address ({task_list_path}); Locator is what every
		// read, mutation, lock and ledger row keys on. Under a remote provider
		// they differ — the display is a URL, the locator a gist:// string.
		Task: task, Path: m.display, Locator: m.locator, Remote: m.remote,
		Template:  m.src.NextTaskTemplate,
		AgentName: agentName, Cwd: cwd,
		SourceIndex: strconv.Itoa(m.index),
		// Fold the task's nested sub-items into the delivered content while
		// Task stays the single-line reservation identity. A flat file (no
		// nesting) folds to the title unchanged, so this is a no-op there.
		// Deliberately fail-safe: the outbound-text safety scans (never-auto,
		// suspected-irreversible) run over declared.Prompt(), so they now inspect
		// the whole folded body — a destructive phrase in a task's nested notes
		// escalates the hand-out instead of auto-sending it, which is the safe
		// direction (more review, never less).
		Content: domain.FoldTaskContent(string(m.data), task),
		// The source's pre-delivery LLM review is opt-in
		// (enable_llm_review_before_auto_send=true, off by default).
		LLMReview: m.src.ReviewBeforeAutoSendEnabled(),
		// Resolved through MaxTasksLimit so a config built in memory (a test
		// harness, the generated-task bootstrap's append) gets the same cap a
		// saved one carries — the review must not outgrow what a manual add can.
		MaxTasks: m.src.MaxTasksLimit(),
		// An auto-send source hands tasks out unattended, so the delivered
		// item must be marked "[-]" as it goes — otherwise the next idle agent
		// is handed the very same "[ ]" line. Composes with LLMReview above:
		// the review runs at delivery and reserves the task it actually chose.
		Reserve: m.src.EnableAutoSendTaskWhenIdle,
		// Gates the noop-vs-pending ESCALATION only (see the field's doc): a
		// list already being worked does not need the operator asked to start
		// another task. Read from the same content NextDeclaredTask parsed, so
		// the two can never disagree about the list they describe.
		InProgress: len(domain.InProgressDeclaredTasks(string(m.data))) > 0,
	}
}

func (d *Daemon) declaredTaskFor(ctx context.Context, s domain.Situation) *domain.DeclaredTask {
	cfg, _, _ := d.snapshot()
	name, err := d.opt.Store.EnsureAgentName(ctx, s.AgentID)
	if err != nil {
		name = ""
	}
	return d.declaredTask(ctx, cfg, domain.AgentTransition{
		AgentID: s.AgentID, AgentType: s.AgentType, WorkspaceID: s.WorkspaceID,
	}, name)
}

// workspaceCacheTTL bounds how long the workspace id→name listing is reused;
// declaredTask runs on every event and must not spawn the herdr CLI each time.
const workspaceCacheTTL = 5 * time.Second

// workspaceName resolves a workspace id to its herdr display name (label).
// It returns "" when no name is resolvable — the Herdr port has no locator
// surface, the listing fails, or the id is unknown.
func (d *Daemon) workspaceName(ctx context.Context, workspaceID string) string {
	if workspaceID == "" {
		return ""
	}
	loc, ok := d.opt.Herdr.(ports.LocatorPort)
	if !ok {
		return ""
	}
	now := d.opt.Clock.Now()
	d.mu.RLock()
	names, at := d.wsNames, d.wsNamesAt
	d.mu.RUnlock()
	if names == nil || now.Sub(at) > workspaceCacheTTL {
		names = map[string]string{}
		if wss, err := loc.ListWorkspaces(ctx); err == nil {
			for _, w := range wss {
				names[w.ID] = w.Label
			}
		} else {
			slog.Warn("workspace listing failed; task-source workspace match falls back to ids", "error", err)
		}
		d.mu.Lock()
		d.wsNames, d.wsNamesAt = names, now
		d.mu.Unlock()
	}
	return names[workspaceID]
}

// paneCwd resolves a pane's working directory (foreground cwd, falling back to
// the shell cwd) for the {cwd} placeholder in next_task_template. It caches per
// pane for workspaceCacheTTL so declaredTask — which runs on the main loop —
// never shells out to `pane get` on every event; a deleted-directory suffix
// ("/path (deleted)") is left as herdr reports it. Returns "" when the Herdr
// port has no inspector surface or the read fails.
func (d *Daemon) paneCwd(ctx context.Context, paneID string) string {
	if paneID == "" {
		return ""
	}
	now := d.opt.Clock.Now()
	d.mu.RLock()
	entry, ok := d.paneCwds[paneID]
	d.mu.RUnlock()
	if !ok || now.Sub(entry.at) > workspaceCacheTTL {
		// NEVER shell out on the main loop: `pane get` can block for its CLI
		// timeout. Refresh in the background and return the cached (or empty)
		// value now — the first {cwd} render for a cold pane is empty and
		// self-heals once the refresh lands (the review path still gets the
		// real cwd via get_context's cwd field, resolved off-loop).
		d.refreshPaneCwd(ctx, paneID)
	}
	return entry.cwd
}

// knownCwd is the agent's working directory from what the daemon already holds
// — the pane-cwd cache, then the roster's published cwd for the same terminal —
// without a herdr call on the loop. "" when neither has it yet.
func (d *Daemon) knownCwd(ctx context.Context, s domain.Situation) string {
	if cwd := d.paneCwd(ctx, s.PaneID); cwd != "" {
		return cwd
	}
	roster, _, err := d.opt.Store.LiveRoster(ctx)
	if err != nil {
		return ""
	}
	for _, a := range roster {
		if a.AgentID == s.AgentID && (s.TerminalID == "" || a.TerminalID == "" || a.TerminalID == s.TerminalID) {
			return strings.TrimSpace(a.Cwd)
		}
	}
	return ""
}

// refreshPaneCwd resolves a pane's working directory off the main loop and
// caches it (foreground cwd, falling back to the shell cwd), deduping
// concurrent refreshes per pane. A failed read caches "" for the TTL so a
// broken `pane get` is not hammered every event.
func (d *Daemon) refreshPaneCwd(ctx context.Context, paneID string) {
	insp, ok := d.opt.Herdr.(ports.InspectorPort)
	if !ok {
		return
	}
	d.mu.Lock()
	if d.paneCwdRefreshing[paneID] {
		d.mu.Unlock()
		return
	}
	d.paneCwdRefreshing[paneID] = true
	d.mu.Unlock()
	d.spawn(func() {
		defer func() {
			d.mu.Lock()
			delete(d.paneCwdRefreshing, paneID)
			d.mu.Unlock()
		}()
		cwd := ""
		if pi, err := insp.PaneInfo(ctx, paneID); err == nil {
			cwd = pi.ForegroundCwd
			if cwd == "" {
				cwd = pi.Cwd
			}
		} else {
			slog.Warn("pane cwd refresh for next-task template failed", "pane", paneID, "error", err)
		}
		d.mu.Lock()
		d.paneCwds[paneID] = paneCwdEntry{cwd: cwd, at: d.opt.Clock.Now()}
		d.mu.Unlock()
	})
}

func (d *Daemon) audit(ctx context.Context, rec domain.AuditRecord) {
	if _, err := d.opt.Store.AppendAudit(ctx, rec); err != nil {
		slog.Error("audit write failed", "error", err)
	}
}

// notify surfaces an operator toast and REPORTS what herdr did with it.
//
// The daemon has no second channel to fall back to (the TUI rings the terminal
// bell; a background process has no terminal), so the value of the result is
// evidential, not corrective: an escalation herdr declined to paint means the
// operator was never interrupted, and the log must be able to say so. Callers
// that only fire-and-forget ignore the return.
//
// A NotifyPort that cannot report delivery yields a !Known result rather than
// a false claim of one — see ports.NotifyResult.
func (d *Daemon) notify(ctx context.Context, title, body string) ports.NotifyResult {
	if d.opt.Notify == nil {
		return ports.NotifyResult{}
	}
	shower, ok := d.opt.Notify.(ports.NotifyShower)
	if !ok {
		if err := d.opt.Notify.Notify(ctx, title, body); err != nil {
			slog.Warn("notification failed", "error", err)
		}
		return ports.NotifyResult{}
	}
	res, err := shower.ShowNotification(ctx, title, body)
	if err != nil {
		slog.Warn("notification failed", "error", err)
		return ports.NotifyResult{}
	}
	if res.Known && !res.Shown {
		// Info, not Warn: herdr routinely declines toasts the operator turned
		// off or rate limited. It is normal traffic — but traffic that means
		// nobody was told, so it is never silent.
		slog.Info("herdr did not display notification",
			"reason", res.Reason, "title", title)
	}
	return res
}

// neverAutoRules maps agent-scoped operator configuration into the unified
// domain matcher. Flat never_auto_patterns are passed separately.
func neverAutoRules(s config.Safety) []domain.NeverAutoRule {
	rules := make([]domain.NeverAutoRule, 0, len(s.NeverAutoRules))
	for _, r := range s.NeverAutoRules {
		rules = append(rules, domain.NeverAutoRule{
			Pattern: r.Pattern, AgentTypes: r.AgentTypes,
			Kind: domain.NeverAutoStrict, Source: domain.NeverAutoOperator,
		})
	}
	return rules
}

// neverAutoActionRules maps the operator's ACTION rules into the matcher. Kind
// is pinned to strict here as well as in NewNeverAutoActionList: an action rule
// must never reach the irreversibility heuristic, which judges different text
// for a different purpose.
func neverAutoActionRules(s config.Safety) []domain.NeverAutoRule {
	rules := make([]domain.NeverAutoRule, 0, len(s.NeverAutoActionRules))
	for _, r := range s.NeverAutoActionRules {
		rules = append(rules, domain.NeverAutoRule{
			Pattern: r.Pattern, AgentTypes: r.AgentTypes,
			Kind: domain.NeverAutoStrict, Source: domain.NeverAutoOperator,
		})
	}
	return rules
}

func confidenceThresholds(cfg config.Config) domain.ConfidenceThresholds {
	return domain.ConfidenceThresholds{
		Minimum:  cfg.ConfidenceThresholds.Minimum,
		Idle:     cfg.ConfidenceThresholds.Idle,
		Approval: cfg.ConfidenceThresholds.Approval,
		Choice:   cfg.ConfidenceThresholds.Choice,
		Error:    cfg.ConfidenceThresholds.Error,
	}
}

func trigger(tr domain.AgentTransition) string {
	if tr.ManualCapture {
		return fmt.Sprintf("manual-capture: %s", tr.Status)
	}
	if tr.AutoIdleSend {
		return fmt.Sprintf("auto-idle-send: %s", tr.Status)
	}
	return fmt.Sprintf("agent-status: %s", tr.Status)
}

// suggestionAction extracts the actionable text from an escalation's
// suggestion ("respond: y" → "y"). Keep in sync with
// frontend.SuggestedAction, which does the same for confirm flows.
func suggestionAction(audit *domain.AuditRecord) string {
	sug := audit.Suggestion
	for _, prefix := range []string{"respond: ", "choose: ", "answer series: ", "on error: ", "LLM suggested: "} {
		if rest, ok := strings.CutPrefix(sug, prefix); ok {
			sug = rest
			break
		}
	}
	if strings.HasPrefix(sug, "send next declared task: ") {
		return domain.ActionNextDeclaredTask
	}
	if strings.HasPrefix(sug, "send inferred next task: ") {
		return domain.ActionNextInferredTask
	}
	// The human-readable "do nothing" suggestion round-trips to the sentinel
	// so a confirmed noop is learned as @noop, never sent as literal text.
	if sug == domain.ActionNoopSuggestion {
		return domain.ActionNoop
	}
	return sug
}

// agentTypeOf resolves the agent type for a signature learned via an
// operator correction: decision history first, then the audit row (which
// records the type observed at escalation time), else "unknown".
func agentTypeOf(history []domain.DecisionRecord, audit *domain.AuditRecord) string {
	for _, h := range history {
		if h.AgentType != "" && h.AgentType != "unknown" {
			return h.AgentType
		}
	}
	if audit != nil && audit.AgentType != "" {
		return audit.AgentType
	}
	return "unknown"
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[len(s)-n:]
	// Never start mid-rune: skip leading UTF-8 continuation bytes.
	for i := 0; i < len(cut) && i < utf8.UTFMax; i++ {
		if !utf8.RuneStart(cut[i]) {
			continue
		}
		return cut[i:]
	}
	return cut
}
