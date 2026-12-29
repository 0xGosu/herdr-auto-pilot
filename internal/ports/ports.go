// Package ports declares the adapter boundary interfaces the domain and
// daemon depend on. Implementations live in internal/store, internal/herdr,
// internal/llm, and internal/notify; fakes for tests live in internal/fakes.
package ports

import (
	"context"
	"errors"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// HerdrPort is the outbound Herdr control surface (CLI via HERDR_BIN_PATH).
type HerdrPort interface {
	// Send delivers literal input text to the target agent pane.
	Send(ctx context.Context, paneID, input string) error
	// ReadPane returns recent pane content for classification.
	ReadPane(ctx context.Context, paneID string, lines int) (string, error)
	// ListAgents returns the current agent set.
	ListAgents(ctx context.Context) ([]domain.AgentTransition, error)
}

// AgentAwareSender is implemented by Herdr adapters that need the agent type
// to deliver input correctly. Call SendToAgent rather than asserting this
// interface directly so older/test adapters continue to use HerdrPort.Send.
type AgentAwareSender interface {
	SendToAgent(ctx context.Context, paneID, agentType, input string) error
}

// ClaudeTypedInputSetter is implemented by Herdr adapters that can deliver text
// to a claude agent as keystrokes rather than a paste ([agents]
// claude_typed_input). Claude wraps a paste in `<pasted_content>` tags and its
// model treats the instructions inside as untrusted, so a hand-out pasted into
// the composer reads as quoted text rather than the operator's request. The
// daemon — the one process that sends — type-asserts it on every config
// (re)load; an adapter without it keeps pasting.
type ClaudeTypedInputSetter interface {
	SetClaudeTypedInput(on bool)
}

// SubmitRetryWaiter is implemented by adapters whose SendToAgent spawns
// asynchronous submit-retry workers (extra Enters pressed while an idle
// agent's status has not moved). One-shot processes type-assert and wait
// before exiting so in-flight retries are not silently lost; long-lived
// callers never need to.
type SubmitRetryWaiter interface {
	WaitSubmitRetries()
}

// SendToAgent delivers input through the agent-aware capability when the
// adapter provides it, otherwise it falls back to the base HerdrPort contract.
func SendToAgent(ctx context.Context, h HerdrPort, paneID, agentType, input string) error {
	if sender, ok := h.(AgentAwareSender); ok {
		return sender.SendToAgent(ctx, paneID, agentType, input)
	}
	return h.Send(ctx, paneID, input)
}

// TaskSendHost is the pane access a task hand-out needs, RECEIVED from the
// daemon rather than held.
//
// The checklist and the config live on the operator surface (internal/frontend
// owns the task-store registry, the [[task_sources]] writer and the
// reserve→send→rollback ordering), while the pane belongs to the daemon — the
// one process allowed to drive herdr. Splitting that ordering across the two
// would break an invariant every comment around it calls load-bearing, so the
// ordering stays whole and the single step that reaches a pane is handed in.
//
// The distinction that makes this safe is CONSTRUCTION, not use: only
// cmd/hap's daemon wiring can build one (internal/frontend may not import
// internal/herdr, and App holds no adapter), so a TUI or CLI process has no
// path to a pane at all. Both are checked by
// frontend.TestFrontendNeverTouchesHerdr, whose exemption register records
// exactly this.
//
// Cwd is best-effort and returns "" when the adapter cannot answer: an empty
// {cwd} must never block a send. Send is the point of no return — the daemon's
// implementation marks the queued action's side_effect immediately before it.
type TaskSendHost interface {
	Cwd(ctx context.Context, paneID string) string
	Send(ctx context.Context, paneID, agentType, prompt string) error
}

// LocatorPort is implemented by Herdr adapters that can report workspace
// and tab display metadata (labels, numbers) for locating agents. Optional:
// callers type-assert and degrade to raw ids when absent.
type LocatorPort interface {
	ListWorkspaces(ctx context.Context) ([]domain.WorkspaceInfo, error)
	ListTabs(ctx context.Context) ([]domain.TabInfo, error)
}

// InspectorPort is implemented by Herdr adapters that can report per-pane
// metadata (tab/workspace ids, working directory) for enriching the LLM
// consult context. Optional: callers type-assert and degrade to empty
// values when absent.
type InspectorPort interface {
	PaneInfo(ctx context.Context, paneID string) (domain.PaneInfo, error)
}

// AgentNamerPort is implemented by stores that can align an agent's short
// name with the name its agent session carries. Optional: the daemon
// type-asserts and skips the session-name sync entirely when absent, so no
// fake store has to grow a method to keep compiling.
//
// AdoptAgentName assigns base, or the first free base-N variant, and returns
// what it actually assigned — the caller compares that to base to learn it
// lost a collision and must push the suffixed name back to the pane.
type AgentNamerPort interface {
	AdoptAgentName(ctx context.Context, agentID, base string) (string, error)
}

// RetentionPort is implemented by stores that can bound their own on-disk
// growth. Optional: callers type-assert and simply skip the sweep when absent,
// so an in-memory or fake store needs no retention support to be usable.
//
// PruneAuditExcerpts blanks the captured pane excerpt on audit rows older than
// cutoff and returns how many it cleared. It KEEPS the rows — only the column
// is emptied — and never touches a row the daemon may still read (see the
// implementation, where that exclusion is a safety control, not a nicety).
//
// FreelistPages and Vacuum are the pair that turns that into reclaimed disk:
// blanking frees pages inside the file, and only a rebuild returns them.
type RetentionPort interface {
	PruneAuditExcerpts(ctx context.Context, now, cutoff time.Time) (int64, error)
	FreelistPages(ctx context.Context) (int64, error)
	Vacuum(ctx context.Context) error
}

// RowRetentionPort is implemented by stores that can delete their own FINISHED
// bookkeeping rows. Optional and SEPARATE from RetentionPort on purpose: a
// store that can blank a column need not be able to prune rows, and growing the
// existing interface would break every fake that already implements it.
//
// PruneAgedRows deletes completed agent actions, resolved consults, processed
// corrections and retries, superseded kill events and confirmed task
// reservations older than cutoff, and blanks the payloads of finished
// consults. It never touches audit_log or decisions, and every exclusion in
// the implementation is a safety control rather than a nicety.
type RowRetentionPort interface {
	PruneAgedRows(ctx context.Context, now, cutoff time.Time) (domain.PruneCounts, error)
}

// RuleExpiryPort is implemented by stores that can age learned rules out: start
// the confidence-decay clock on rows that have none, record how long a rule has
// sat at zero confidence, and delete one that has outlived the removal window
// (domain.ConfidenceDecay). Optional and separate for the same reason as its
// neighbours — the daemon type-asserts, and a store without it simply never
// expires a rule.
//
// This is the one place learned rules and their decisions are deleted without
// an operator typing the command, so each write is conditional on the state its
// caller read: see the implementations for what each compare protects.
type RuleExpiryPort interface {
	// StampDecayAnchors starts the clock, at now, on every rule with no anchor
	// and returns how many it stamped.
	StampDecayAnchors(ctx context.Context, now time.Time) (int64, error)
	// ClearZeroSinceStamps forgets every zero-since stamp and returns how many
	// rules it cleared; called while no removal window is running.
	ClearZeroSinceStamps(ctx context.Context) (int64, error)
	// SetSignatureZeroSince moves a rule's zero-since stamp from was to at
	// (the zero time clears it), only while the row still holds was.
	SetSignatureZeroSince(ctx context.Context, signature string, was, at time.Time) (bool, error)
	// DeleteStaleSignature removes the rule with its decision history,
	// embedding and snapshot, only while its decay anchor and zero-since stamp
	// are still the ones in state. Returns whether it was removed and the
	// number of decision rows that went with it.
	DeleteStaleSignature(ctx context.Context, state domain.SignatureState) (deleted bool, decisions int64, err error)
}

// NodePruner is implemented by stores that can retire ANOTHER, long-offline
// node's agent rows (`hap nodes prune`). Optional for the same reason as
// RowRetentionPort: the fakes that predate it need not grow it, and a front
// end whose store lacks it refuses the prune rather than reporting nothing
// removed.
//
// PruneOfflineNode re-checks, inside its own transaction, that nothing was
// heard from the node after cutoff (domain.ErrNodeHeardSince otherwise), and
// refuses this node itself (domain.ErrNodePruneSelf).
type NodePruner interface {
	PruneOfflineNode(ctx context.Context, nodeID string, cutoff time.Time) (domain.NodePruneCounts, error)
}

// KnowledgeFingerprinter is implemented by stores that can digest the rows
// the semantic match index is built from (signature_embeddings), so the daemon
// can skip a rebuild when a fleet pull moved nothing the index reads. Optional:
// absent — or on an error — the daemon rebuilds on every refresh, as it always
// did. Equal digests must mean identical rows; the value is otherwise opaque.
type KnowledgeFingerprinter interface {
	SignatureEmbeddingsFingerprint(ctx context.Context) (string, error)
}

// RuleStateFingerprinter is implemented by stores that can digest the learned
// rule STATE a re-rank candidate listing renders (each rule's mode, decision
// floor and decision history). With KnowledgeFingerprinter it lets the daemon
// keep in-flight re-rank verdicts across a fleet pull that moved nothing a
// listing reads. Optional, and separate so neither capability breaks a fake
// implementing the other: absent — or on an error — every refresh invalidates,
// as it always did.
type RuleStateFingerprinter interface {
	RuleStateFingerprint(ctx context.Context) (string, error)
}

// RevisionReporter is implemented by stores that can report an opaque change
// token: equal tokens mean a read would return the same rows. The TUI polls it
// and re-reads its data only when it moves. Optional: absent — or on an error —
// the TUI re-reads on every tick, as it always did.
type RevisionReporter interface {
	Revision(ctx context.Context) (string, error)
}

// VisiblePaneReader is implemented by Herdr adapters that can read the pane's
// current on-screen content (as opposed to ReadPane's consuming "recent"
// delta). Used to recover a standing numbered menu when delivering an
// operator's confirmed reply. Optional: callers type-assert and fall back to
// ReadPane when absent.
type VisiblePaneReader interface {
	ReadPaneVisible(ctx context.Context, paneID string, lines int) (string, error)
}

// KeystrokeSender is implemented by Herdr adapters that can press a single
// key in a pane (`herdr pane send-keys`) WITHOUT submitting text — arrows to
// sweep a multi-tab question form, digits to answer it. Optional: callers
// type-assert and degrade (single-frame capture, escalate instead of a
// partial answer) when absent.
type KeystrokeSender interface {
	SendKey(ctx context.Context, paneID, key string) error
}

// KeystrokeSequenceSender is the optional batched counterpart used when a TUI
// must receive one ordered navigation sequence. Herdr supports multiple keys in
// one `pane send-keys` invocation; callers fall back to KeystrokeSender when
// this capability is absent.
type KeystrokeSequenceSender interface {
	SendKeys(ctx context.Context, paneID string, keys ...string) error
}

// ChordSender is implemented by Herdr adapters that can write a raw terminal
// escape sequence to a pane as literal input, submitting nothing. It is the
// escape hatch for chords herdr's key vocabulary cannot express — notably
// Shift+Tab (CSI Z), which `pane send-keys shift+tab` accepts and then delivers
// as a bare TAB, so the agent never sees the modifier. Optional: callers
// type-assert and refuse (never fall back to a key name that silently no-ops).
type ChordSender interface {
	SendChord(ctx context.Context, paneID, chord string) error
}

// FocusPort is implemented by Herdr adapters that can bring a tab/pane into
// view. Optional: callers type-assert and report "not supported" when absent.
type FocusPort interface {
	FocusPane(ctx context.Context, tabID, paneID string) error
}

// EventPort is the inbound Herdr event subscription (raw socket).
type EventPort interface {
	// Subscribe streams agent-status transitions until ctx is done.
	// Implementations reconnect with backoff and never send actions.
	Subscribe(ctx context.Context, out chan<- domain.AgentTransition) error
}

// EscalationAttentionLister is the OPTIONAL store capability the daemon uses to
// announce escalations on the orchestrator stream: this node's rows still
// awaiting an answer ('escalated', plus the transient 'auto_accepting' so a
// claim that reverts is still known), with no eligibility filter and no age
// limit, in ascending id order after afterID — a keyset page, so a backlog of
// any size is walked in full.
type EscalationAttentionLister interface {
	EscalationsAwaitingAttention(ctx context.Context, afterID int64, limit int) ([]domain.AuditRecord, error)
}

// AuditActorWriter is the OPTIONAL store capability that settles an audit row
// AND names who settled it (domain.AuditRecord.Actor) in the same statement —
// the same guards and return values as the StorePort method each one extends.
// Display-only: a store without it settles the row unattributed.
type AuditActorWriter interface {
	ResolveEscalationBy(ctx context.Context, auditID int64, actor string) (bool, error)
	DismissEscalationBy(ctx context.Context, auditID int64, actor string) error
	UpdateAuditStatusBy(ctx context.Context, auditID int64, status, actor string) error
	DismissEscalationsBeforeBy(ctx context.Context, cutoff time.Time, actor string) (int64, error)
	DismissEscalationsBeforeOnBy(ctx context.Context, cutoff time.Time, nodeID, actor string) (int64, error)
}

// StreamLog is the machine-local orchestrator event log behind
// `hap stream orchestrator` (internal/streamlog).
//
// Append is BEST-EFFORT by contract: it runs after the change it describes has
// committed, so a caller logs a failure and carries on — an event log must
// never turn a change that landed into a reported failure. A nil StreamLog
// means no events, which is what keeps every existing fake usable.
type StreamLog interface {
	// Append records ev, returning its sequence number, or 0 when ev.Dedupe
	// named an event already in the log.
	Append(ctx context.Context, ev domain.StreamEvent) (int64, error)
	// Head is the highest sequence number ever assigned (0 for a fresh log).
	Head(ctx context.Context) (int64, error)
	// Floor is the lowest sequence number still retained (0 when empty).
	Floor(ctx context.Context) (int64, error)
	// Since returns up to limit events after seq, oldest first.
	Since(ctx context.Context, after int64, limit int) ([]domain.StreamEvent, error)
	// Seen reports whether this dedupe mark is set.
	Seen(ctx context.Context, dedupe string) (bool, error)
	// Prune deletes events recorded before cutoff; dedupe marks are kept.
	Prune(ctx context.Context, cutoff time.Time) (int64, error)
	// ForgetMarks removes the dedupe marks under prefix that keep rejects.
	ForgetMarks(ctx context.Context, prefix string, keep func(key string) bool) (int64, error)
	// Replaced reports whether the log's file was deleted or replaced since it
	// was opened, so that this handle no longer reads the machine's log.
	Replaced() (bool, error)
	// RecordedSince returns the events recorded at or after at, oldest first.
	RecordedSince(ctx context.Context, at time.Time) ([]domain.StreamEvent, error)
	// Acknowledge records that the orchestrator handled everything up to seq.
	// It never moves back.
	Acknowledge(ctx context.Context, seq int64) error
	// Acknowledged is the last acknowledged seq, and false when none is.
	Acknowledged(ctx context.Context) (seq int64, ok bool, err error)
	// NoteWatchReturn records that a one-shot watch returned at at, forgets
	// the returns before since, and reports how many are left.
	NoteWatchReturn(ctx context.Context, at, since time.Time) (int, error)
	// ForgetWatchReturns drops every recorded return.
	ForgetWatchReturns(ctx context.Context) error
}

// ChatLog is this machine's chat messages (internal/chatlog).
type ChatLog interface {
	// Append stores m, returning its sequence number here, or 0 when a message
	// with the same ID is already stored.
	Append(ctx context.Context, m domain.ChatMessage) (int64, error)
	// Latest returns the channel's newest messages, up to limit, oldest first.
	Latest(ctx context.Context, channel string, limit int) ([]domain.ChatMessage, error)
	// Page returns up to limit of the channel's messages, oldest first, leaving
	// out the newest offset, and how many the channel has in all.
	Page(ctx context.Context, channel string, offset, limit int) (msgs []domain.ChatMessage, total int, err error)
	// Since returns up to limit of the channel's messages after seq, oldest first.
	Since(ctx context.Context, channel string, after int64, limit int) ([]domain.ChatMessage, error)
	// Head is the highest sequence number ever assigned (0 for a fresh log).
	Head(ctx context.Context) (int64, error)
	// SentSince counts the messages agent posted on node since the given time.
	SentSince(ctx context.Context, node, agent string, since time.Time) (int, error)
	// Counts returns how many retained messages each channel has.
	Counts(ctx context.Context) (map[string]int, error)
	// Newest returns the last message of every channel that has one.
	Newest(ctx context.Context) ([]domain.ChatMessage, error)
	// Recent returns the newest messages of all channels, oldest first.
	Recent(ctx context.Context, limit int) ([]domain.ChatMessage, error)
	// CountSince counts the channel's messages after seq.
	CountSince(ctx context.Context, channel string, after int64) (int, error)
	// Prune deletes messages stored before cutoff, and the wakes they caused.
	Prune(ctx context.Context, cutoff time.Time) (int64, error)

	// Join puts an agent of this machine in a channel. One that left stays out
	// unless rejoin is set. A different terminalID is a different agent.
	Join(ctx context.Context, channel, agentID, terminalID string, rejoin bool) error
	// Leave takes an agent out; false means it was not in.
	Leave(ctx context.Context, channel, agentID, terminalID string) (bool, error)
	// Members maps the channel's agents to the terminal each joined from.
	Members(ctx context.Context, channel string) (map[string]string, error)

	// Unscanned returns up to limit messages not yet searched for mentions.
	Unscanned(ctx context.Context, limit int) ([]domain.ChatMessage, error)
	// RecordScan stores the wakes found in the messages up to and including
	// through, and marks those searched, in one step: each message is searched
	// once, whatever restarts in between.
	RecordScan(ctx context.Context, through int64, wakes []domain.ChatWake) error
	// PendingWakes returns every wake not yet made.
	PendingWakes(ctx context.Context) ([]domain.ChatWake, error)
	// ClaimWakes takes an agent's wakes off the list and records when it was
	// woken. It runs BEFORE the keystrokes: a mention wakes at most once.
	ClaimWakes(ctx context.Context, agentID string, seqs []int64, at time.Time) error
	// MoveWakes hands wakes kept under one key to another, on any terminal.
	MoveWakes(ctx context.Context, from, to string, seqs []int64) error
	// MarkRead keeps messages the agent has now read from waking it.
	MarkRead(ctx context.Context, channel, agentID string, from, to int64) error
	// LastWake is when the agent was last woken (zero: never).
	LastWake(ctx context.Context, agentID string) (time.Time, error)
	// WakesSince counts the agent's wakes after since, up to a day back.
	WakesSince(ctx context.Context, agentID string, since time.Time) (int, error)
	// LastChannelWake is when @channel last woke this channel, or is due to.
	LastChannelWake(ctx context.Context, channel string) (time.Time, error)
}

// ChatOutbox is the half of the chat log that tracks what other machines have
// not received yet (internal/chatlog).
type ChatOutbox interface {
	// Append stores a message that arrived; see ChatLog.
	Append(ctx context.Context, m domain.ChatMessage) (int64, error)
	// Address queues every message self posted since the last call for nodes.
	Address(ctx context.Context, self string, nodes []string, now time.Time) error
	// Undelivered returns the oldest messages node has not confirmed.
	Undelivered(ctx context.Context, node string, limit int) ([]domain.ChatMessage, error)
	// Overdue returns messages queued for node before cutoff and not yet held.
	Overdue(ctx context.Context, node string, cutoff time.Time, limit int) ([]domain.ChatMessage, error)
	// MarkHeld records that the message waits in the shared database.
	MarkHeld(ctx context.Context, node string, seq int64) error
	// Delivered settles a confirmed message, reporting whether it was held.
	Delivered(ctx context.Context, node, id string) (held bool, err error)
	// Waiting counts the unconfirmed messages per machine.
	Waiting(ctx context.Context) (map[string]int, error)
}

// ChatPeerStore is the optional store capability the machine-to-machine chat
// uses: the shared database introduces two machines to each other, and keeps
// messages for one that is away.
type ChatPeerStore interface {
	ListNodes(ctx context.Context) ([]domain.NodeInfo, error)
	// PutChatSignal replaces this node's one message to node `to`.
	PutChatSignal(ctx context.Context, to, payload string, at time.Time) error
	// ClearChatSignals deletes what this node wrote, to one node or ("") all.
	ClearChatSignals(ctx context.Context, to string) error
	// ChatSignals returns what other nodes wrote to this one, by sender.
	ChatSignals(ctx context.Context) (map[string]string, error)

	// HoldChat stores a message for a node that did not confirm it.
	HoldChat(ctx context.Context, to string, m domain.ChatMessage, at time.Time) error
	// HeldChat returns messages held for this node, oldest first. NodeID is the
	// node that held it, whatever the row says.
	HeldChat(ctx context.Context, limit int) ([]domain.ChatMessage, error)
	// TakeHeldChat deletes a message held for this node, once it is stored.
	TakeHeldChat(ctx context.Context, id string) error
	// DropHeldChat deletes a message this node held for `to`.
	DropHeldChat(ctx context.Context, to, id string) error
	// ExpireHeldChat deletes what this node held before cutoff.
	ExpireHeldChat(ctx context.Context, cutoff time.Time) (int64, error)
}

// PeerServers are the servers that help two machines connect.
type PeerServers struct {
	STUN []string
	// TURN relays the traffic when no direct path exists; empty for none.
	TURN               string
	Username, Password string
}

// PeerTransport opens encrypted connections straight between two machines.
// Each side's description has to be carried to the other by somebody else.
type PeerTransport interface {
	Offer(ctx context.Context, s PeerServers) (conn PeerConn, offer string, err error)
	Answer(ctx context.Context, s PeerServers, offer string) (conn PeerConn, answer string, err error)
}

// PeerConn is one connection, usable once Opened is closed. Frames arrive whole
// and in order. Closed is closed when it ends, for whatever reason, and it never
// comes back.
type PeerConn interface {
	// Accept applies the other side's answer (the offering side only).
	Accept(answer string) error
	Opened() <-chan struct{}
	Closed() <-chan struct{}
	Recv() <-chan []byte
	Send(frame []byte) error
	Close()
	// Via says how the two are connected: "direct" or "relay".
	Via() string
}

// ChatChannelStore is the optional store capability behind the chat channel
// list, which every machine sharing the store agrees on.
type ChatChannelStore interface {
	// CreateChatChannel registers a channel; false means it already existed.
	CreateChatChannel(ctx context.Context, c domain.ChatChannel) (bool, error)
	ChatChannels(ctx context.Context) ([]domain.ChatChannel, error)
}

// NotifyPort surfaces escalations and critical failures to the operator.
type NotifyPort interface {
	Notify(ctx context.Context, title, body string) error
}

// NotifyResult reports what herdr did with a notification. Shown == false is
// not a failure: herdr answered and declined to paint the toast, naming why
// in Reason ("disabled", "rate_limited", "no_foreground_client", "busy").
//
// Known separates "herdr answered, and the answer was no" from "we never
// found out". Only the socket method reports delivery; the CLI
// (`notification show`) exits 0 whether or not a toast was painted, so a
// caller that fell back to it holds no evidence either way. The zero value is
// therefore the unknown one — a result nobody filled in never claims delivery
// — and !Known must be read as "assume the operator was not reached".
type NotifyResult struct {
	Shown  bool
	Reason string
	Known  bool
}

// NotifyShower is the optional richer form of NotifyPort: it reports whether
// the notification was actually displayed, so a caller that must reach the
// operator can fall back to another channel (the TUI falls back to the
// terminal bell) instead of assuming a silently-dropped toast landed.
// Type-assert it off a NotifyPort at the call site and degrade when absent.
type NotifyShower interface {
	ShowNotification(ctx context.Context, title, body string) (NotifyResult, error)
}

// EmbedderPort turns masked salient text into a semantic vector for
// signature matching. Implementations must be safe for concurrent use and
// must return errors — never panic — when the model is unavailable, so the
// daemon can degrade to text matching.
type EmbedderPort interface {
	// EmbedText returns the L2-normalized embedding of text.
	EmbedText(ctx context.Context, text string) ([]float32, error)
	// ModelID identifies the loaded model (basename of the gguf) so stored
	// vectors can be scoped to the model that produced them.
	ModelID() string
	// Dims is the embedding dimensionality (0 before the first successful
	// model load).
	Dims() int
	// Close releases the model.
	Close() error
}

// LLMPort consults the operator-configured local LLM CLI for a suggestion.
type LLMPort interface {
	// Consult launches the LLM CLI for the situation and returns the staged
	// decision, or an error on timeout / no submission / unparseable result.
	Consult(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error)
	// Configured reports whether an LLM CLI is configured.
	Configured() bool
}

// SessionReportingLLM is implemented by LLM adapters that can say which CLI
// conversation a consult actually ran as. Optional: callers type-assert and
// degrade to the id they passed in (or to none at all).
//
// It exists because the session id must survive a FAILED consult — a timeout or
// a no-submit still wrote a transcript, and still raises the escalation an
// operator dismisses — so it cannot ride on the decision, which is nil exactly
// then. The adapter cannot write it either: its store is a ReadStore.
type SessionReportingLLM interface {
	// ConsultWithSession is Consult plus the session id the run used. The id
	// is returned on the error path too, and is "" when unknown.
	ConsultWithSession(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, string, error)
}

// SessionReportingTaskGenerator is the GenerateTask counterpart of
// SessionReportingLLM. Task generation is the largest single producer of CLI
// transcripts, so it reports its session id the same way.
type SessionReportingTaskGenerator interface {
	GenerateTaskWithSession(ctx context.Context, req domain.TaskGenRequest) (string, string, error)
}

// TaskGeneratorPort is an optional capability of the LLM adapter: a one-shot
// task suggestion for an idle agent with no task source
// (llm.task_generate_command). The suggested task is the subprocess's
// stdout. Callers type-assert and degrade gracefully when absent.
type TaskGeneratorPort interface {
	// GenerateTask runs the configured generate-task CLI and returns the
	// suggested task text, or an error on timeout / failure / empty output.
	GenerateTask(ctx context.Context, req domain.TaskGenRequest) (string, error)
	// GenerateTaskConfigured reports whether a generate-task CLI is configured.
	GenerateTaskConfigured() bool
}

// RerankerPort is an optional capability of the LLM adapter: a one-shot run
// that RE-RANKS the learned rules a cosine search already admitted, so an LLM
// judge — not a similarity number — decides which one (if any) answers the
// situation (llm.reranking_command). Callers type-assert and degrade
// gracefully when absent, which for this feature means "behave exactly as hap
// did before it existed".
//
// Like TaskGeneratorPort and unlike Consult it stages nothing and uses no MCP
// server: the verdict is the subprocess's stdout, parsed by
// domain.ParseRerankVerdict. That is deliberate rather than incidental — the
// consult path holds a one-pending-llm_requests-row-per-agent guard, and a
// re-rank running there would starve the real consults that guard exists for.
type RerankerPort interface {
	// Rerank runs the configured judge CLI and returns its raw stdout, or an
	// error on spawn failure / non-zero exit / timeout / empty output. The
	// caller parses it; every error degrades to the un-judged cosine answer.
	Rerank(ctx context.Context, req domain.RerankRequest) (string, error)
	// RerankConfigured reports whether a re-ranking CLI is configured.
	RerankConfigured() bool
}

// LearnFromUserPort is an optional capability of the LLM adapter: a one-shot
// run that records a lesson in the agent's own project memory after the
// operator CORRECTS an escalation (llm.learn_from_user_command). Callers
// type-assert and degrade gracefully when absent.
//
// Unlike Consult it stages nothing and returns no decision — the CLI's side
// effect is the edit it makes to a file in the agent's working directory.
// NOTHING is parsed out of the returned string: it is the run's TRANSCRIPT
// (stdout and stderr, labelled), carried to the audit row purely so the
// operator can read what the CLI said and diagnose a failure.
type LearnFromUserPort interface {
	// LearnFromUser runs the configured CLI in the agent's working directory
	// and returns the run's transcript, or an error on spawn failure /
	// non-zero exit / timeout. The transcript is returned on the ERROR path
	// too — a failed run's stderr is the whole point. Empty output is NOT an
	// error: the CLI's job is to edit a file, not to print anything.
	LearnFromUser(ctx context.Context, req domain.LearnRequest) (string, error)
	// LearnFromUserConfigured reports whether a learn-from-user CLI is
	// configured.
	LearnFromUserConfigured() bool
}

// SessionReportingLearner is the LearnFromUser counterpart of
// SessionReportingLLM: it reports which CLI conversation the run actually used,
// on the error path too, so a failed run stays traceable to the transcript it
// left behind.
type SessionReportingLearner interface {
	LearnFromUserWithSession(ctx context.Context, req domain.LearnRequest) (string, string, error)
}

// TaskStore is the persistence boundary for a declared task source's markdown
// checklist. Implementations: internal/taskstore/local (the filesystem, and the
// default) and internal/taskstore/gist (a file inside a GitHub gist).
//
// A locator identifies one list — a canonical filesystem path, or a scheme'd
// string like "gist://<id>/<file>" (see internal/tasklocator).
type TaskStore interface {
	// Read returns the list's raw bytes. A locator naming a list that does not
	// exist yet MUST wrap fs.ErrNotExist, because callers already branch on
	// that to decide whether to create one.
	Read(ctx context.Context, locator string) ([]byte, error)

	// Mutate applies fn to the list's content as ONE atomic read-modify-write
	// and returns the resulting checklist. wait bounds acquisition of the
	// cross-process lock (<= 0 blocks). A mutator error writes ZERO bytes.
	//
	// fn runs INSIDE the critical section, and that is a correctness
	// requirement rather than a convenience. Every mutator hap has checks and
	// claims in the same pass — Reserve runs ExpectText then marks "[-]";
	// ApplyReview mutates, re-resolves the send target against the post-mutation
	// list, re-screens it through the safety gates, then reserves; the
	// pre-delivery review re-reads the kill switch immediately before the write.
	// A Get/Put split would move those checks outside the lock and reintroduce
	// the double-delivery race the design exists to prevent.
	Mutate(ctx context.Context, locator string, wait time.Duration,
		fn func(content string) (string, error)) ([]domain.ChecklistItem, error)
}

// EnsureCreator creates a task list that does not exist yet.
//
// Optional: Mutate deliberately requires the list to exist, so a typo in a
// configured path fails loudly instead of silently minting an empty checklist.
// Only the generated-task bootstrap — which is supposed to create one — needs
// this. Callers type-assert and report "not supported" when absent.
type EnsureCreator interface {
	// Ensure creates the list with initial content if it is missing, reporting
	// whether it created it. Idempotent, and it NEVER overwrites existing
	// content.
	//
	// initial must NOT be blank. A remote backend can be unable to store a
	// blank list at all — GitHub refuses a blank gist file outright — so
	// "create it empty and fill it in a moment" is not a portable pattern, even
	// though it works on a local file. Callers pass the list's header.
	Ensure(ctx context.Context, locator, initial string) (created bool, err error)
}

// TaskListStore is the OPTIONAL store capability behind the `database`
// task-source provider: checklists kept as rows in hap's own database, so that
// under a shared (turso) store every node's lists are visible — and editable —
// from every other node's TUI and CLI.
//
// Lists are addressed by (node, name), never by this store's own node alone: an
// operator on one machine edits another machine's list through the same
// methods, which is why every method takes the node id explicitly rather than
// defaulting to NodeID(). The daemon that owns a node is still the only one
// handing its items out, so the ownership model of every other node-owned
// table holds for the hand-out path; a concurrent operator edit is resolved by
// the revision compare-and-swap inside MutateTaskList (one node) or by the
// sync engine's last-push-wins (two nodes, one sync window).
type TaskListStore interface {
	NodeID() string
	// ReadTaskList returns the list, or an error wrapping fs.ErrNotExist when
	// no such list exists — the same contract TaskStore.Read has.
	ReadTaskList(ctx context.Context, nodeID, name string) (domain.StoredTaskList, error)
	// MutateTaskList applies fn to the current content and writes the result
	// only if nobody else wrote in between (compare-and-swap on the revision),
	// re-reading and re-applying fn on a lost race. fn therefore runs inside
	// the critical section in the sense that matters — a write is never based
	// on a stale read — and may run more than once, so it must be a pure
	// function of the content it is handed. A mutator error writes nothing.
	// A missing list is an error wrapping fs.ErrNotExist; Mutate never creates.
	MutateTaskList(ctx context.Context, nodeID, name string, now time.Time,
		fn func(content string) (string, error)) (string, error)
	// EnsureTaskList creates the list when it is missing and reports whether
	// it did. It never overwrites existing content.
	EnsureTaskList(ctx context.Context, nodeID, name, agentName, initial string, now time.Time) (created bool, err error)
	// ListTaskLists is a FLEET read: every node's lists, ordered by node then
	// name, so the unified Tasks view can show another machine's queues.
	ListTaskLists(ctx context.Context) ([]domain.StoredTaskList, error)
}

// TaskListDeleter is the OPTIONAL store capability that removes a task list
// outright. Separate from TaskListStore rather than a method on it: three
// fakes implement that interface today, and a store that cannot delete simply
// never does — the same shape RowRetentionPort has against RetentionPort.
//
// locator is the caller's canonical db:// locator for (nodeID, name). The
// store does not mint one: internal/tasklocator is the ONE canonicalizer and
// internal/store deliberately does not import it, which would pull
// internal/config in for a string join. The locator is what addresses the
// task_reservations rows that pointed at this list — they carry the canonical
// locator in source_path with no foreign key behind it, and PruneAgedRows
// spares an unconfirmed one at ANY age so reclaimStrandedTasks can return its
// item to "[ ]". Left behind, that reclaim re-reads a list that no longer
// exists on every sweep, forever. So the two deletes are one transaction.
type TaskListDeleter interface {
	DeleteTaskList(ctx context.Context, nodeID, name, locator string) (deleted bool, err error)
}

// TaskListRemover is the OPTIONAL backend capability behind a forced removal,
// the mirror of EnsureCreator one layer up: it addresses the list by LOCATOR,
// so it reaches another node's row exactly as Mutate does.
//
// Implemented ONLY by the database backend. A local file and a gist entry are
// the operator's own to remove — hap did not create the directory or the gist
// and must not delete out of either — so those backends decline and the
// refusal names the address the operator should go to instead.
type TaskListRemover interface {
	// Delete removes the list and reports whether a list was there to remove.
	// A missing list is (false, nil), never an error: the caller asked for it
	// to be gone and it is.
	Delete(ctx context.Context, locator string) (deleted bool, err error)
}

// RemoteTaskStore marks a store whose reads and writes leave the machine.
//
// Optional, and the daemon's whole risk control: absent, every task-list read
// and mutation runs inline on the main select loop exactly as it always has;
// present, the daemon serves reads from an in-memory snapshot refreshed off the
// loop. Gating on the interface rather than on config is what keeps the default
// provider's behaviour — and its entire test suite — untouched.
//
// Known gap: mutations still run inline. They are bounded (the lock wait plus
// two round trips, all inside one deadline) but a slow backend does delay the
// loop. The intended fix is to move the whole delivery EPISODE into a goroutine
// funnelled back through one outcome channel, as consultLLM does — not to split
// each mutation into a request/response pair, which would spread the
// audit → reserve → send → ledger ordering across loop turns.
type RemoteTaskStore interface {
	Remote() bool
}

// TaskStoreRemote reports whether a store's calls leave the machine, defaulting
// to false for a store that does not declare itself. It is the free-function
// form of the type assertion, so call sites do not each repeat it.
func TaskStoreRemote(s TaskStore) bool {
	r, ok := s.(RemoteTaskStore)
	return ok && r.Remote()
}

// FleetSyncStats is the sync engine's view of a node's shared database.
type FleetSyncStats struct {
	// PendingOps counts local writes not yet pushed.
	PendingOps int64
	// MainWALBytes and RevertWALBytes size the local write-ahead logs, which a
	// sync database never checkpoints on its own.
	MainWALBytes, RevertWALBytes int64
	LastPull, LastPush           time.Time
	NetworkSentBytes             int64
	NetworkReceivedBytes         int64
	// Revision is the remote's opaque revision; displayed, never parsed.
	Revision string
}

// FleetSyncPort is the shared database's sync engine, as the daemon drives it:
// pull remote changes, push local ones, compact the local log. Optional — under
// the local engine there is nothing to sync and the daemon never has one. The
// operations take no context on purpose: the engine must never be cancelled
// mid-flight (an abandoned operation wedges the next one), so a caller bounds
// them by scheduling, not by deadline.
type FleetSyncPort interface {
	Pull() (changed bool, err error)
	Push() error
	Checkpoint() error
	Stats(ctx context.Context) (FleetSyncStats, error)
}

// PushBacklogPort is an optional capability of a FleetSyncPort whose Push sends
// a large backlog in slices: Backlog reports that the last one stopped with more
// to send, so the caller pushes again as soon as it has done its other work.
type PushBacklogPort interface{ Backlog() bool }

// StorePort is the persistence boundary. Write-ownership is partitioned:
// daemon-exclusive writers for signatures/agent_rate/error_retries/decisions,
// daemon-emitted audit rows, and signature_embeddings (with one maintenance
// exception: `hap signatures reembed` rewrites signature_embeddings from the
// CLI process when no daemon is running); front-ends write
// corrections/kill_events; the mcp process writes llm_decisions only.
type StorePort interface {
	DaemonStore
	FrontendStore
	MCPStore
	Close() error
}

// DaemonStore is the daemon-exclusive write surface plus shared reads.
type DaemonStore interface {
	ReadStore
	// WithAgentAutomation serializes a final disabled-state check and an
	// autonomous action against SetAgentDisabled across processes. It returns
	// disabled=true without calling fn when the operator disabled the agent.
	WithAgentAutomation(ctx context.Context, agentID string, fn func()) (disabled bool, err error)

	// The agent-action queue's daemon half: claim a pending row, write its
	// terminal outcome, hand a claim back when it could not be carried
	// through, and recover claims a crash left behind.
	//
	// ReclaimRunningAgentActions runs at daemon START and is not optional:
	// 'running' means "a daemon holds this claim", and at startup none does,
	// so a row left there would be invisible to the drain forever while the
	// surface that queued it polls to its timeout.
	PendingAgentActions(ctx context.Context) ([]domain.AgentAction, error)
	// DeleteCorrection removes an unprocessed correction — the compensating
	// write for a delivery the safety controls refused, so a vetoed reply
	// cannot resolve the escalation it was never delivered for.
	DeleteCorrection(ctx context.Context, id int64) (bool, error)
	ClaimAgentAction(ctx context.Context, id int64, now time.Time) (bool, error)
	FinishAgentAction(ctx context.Context, id int64, status domain.AgentActionStatus, errText, result string, now time.Time) (bool, error)
	ReleaseAgentAction(ctx context.Context, id int64, now time.Time) (bool, error)
	// ReclaimRunningAgentActions recovers claims a crash left behind, splitting
	// them: an action that had not reached its side effect goes back to the
	// queue, one that HAD is failed. Delivery is not idempotent, so a replayed
	// action would type an operator's answer twice.
	ReclaimRunningAgentActions(ctx context.Context, now time.Time) (requeued, failed int64, err error)
	// MarkAgentActionSideEffect records that an action is about to do
	// something the world will remember. Called immediately before the
	// keystrokes, so a daemon that dies leaves evidence rather than a row that
	// looks untouched.
	MarkAgentActionSideEffect(ctx context.Context, id int64, now time.Time) error
	// FinishAgentActionWithdrawn fails an action AND removes its paired
	// correction in one transaction — the refusal path, where the audit row
	// must be left untouched and the two writes cannot be separated to achieve
	// that.
	FinishAgentActionWithdrawn(ctx context.Context, id int64, errText string, correctionID int64, now time.Time) (bool, error)

	UpsertSignature(ctx context.Context, s domain.SignatureState) error
	// EnsureSignature atomically creates a fresh signature state row if none
	// exists yet (INSERT OR IGNORE) — never touching an existing row. The
	// daemon uses it to make LLM-learned signatures CLI-addressable (#175).
	EnsureSignature(ctx context.Context, s domain.SignatureState) error
	RecordDecision(ctx context.Context, d domain.DecisionRecord) (int64, error)
	AppendAudit(ctx context.Context, a domain.AuditRecord) (int64, error)
	UpdateAuditStatus(ctx context.Context, auditID int64, status string) error
	// EscalateAudit demotes a row to escalated WITH the reason and a
	// confirmable suggestion (a bare status flip leaves the operator an
	// unexplained, unconfirmable queue entry).
	EscalateAudit(ctx context.Context, auditID int64, rationale, suggestion string) error

	// Auto-accept lifecycle. These are ADDED to DaemonStore rather than
	// borrowed from FrontendStore: no existing front-end write method moves,
	// so the write partition is preserved.
	//
	// The four mutating calls return a `claimed` boolean instead of erroring on
	// zero affected rows, matching ResolveEscalation's race-safe contract —
	// losing the row to a concurrent operator is an ordinary outcome, and only
	// the writer that actually claimed it may apply the one-time side effect.

	// AutoAcceptableEscalations returns aged pending escalations, oldest first,
	// narrowed on status/created_at/situation_type only (one cutoff per enabled
	// type). Every judgement-bearing filter is the caller's.
	AutoAcceptableEscalations(ctx context.Context, cutoffs map[domain.SituationType]time.Time) ([]domain.AuditRecord, error)
	// ClaimForAutoAccept moves escalated -> auto_accepting, before delivery.
	ClaimForAutoAccept(ctx context.Context, auditID int64) (bool, error)
	// MarkAutoAccepted moves auto_accepting -> auto_accepted, after delivery.
	// whileFSP records whether full self-prompting caused it, written in the
	// same guarded update as the status.
	MarkAutoAccepted(ctx context.Context, auditID int64, whileFSP bool) (bool, error)
	// RevertAutoAccept moves auto_accepting -> escalated when delivery failed.
	RevertAutoAccept(ctx context.Context, auditID int64) (bool, error)
	// ReclaimAbandonedAutoAccepts returns every row left mid-delivery by a
	// crashed or replaced daemon to the pending queue, reporting the count.
	ReclaimAbandonedAutoAccepts(ctx context.Context) (int64, error)
	// DismissEscalationWithReason retires an escalation from either
	// non-terminal state, appending the machine reason to its rationale.
	DismissEscalationWithReason(ctx context.Context, auditID int64, reason string) (bool, error)

	UpdateAgentRate(ctx context.Context, r domain.AgentRate) error
	UpsertErrorRetry(ctx context.Context, e domain.ErrorRetry) error
	ResetErrorRetry(ctx context.Context, errorSignature string) error
	MarkCorrectionProcessed(ctx context.Context, id int64) error
	// MarkLLMRetryProcessed marks a queued LLM-retry request consumed.
	MarkLLMRetryProcessed(ctx context.Context, id int64) error
	// RetireEscalationForRetry atomically moves the source escalation from
	// "escalated" to "retried" once a retry passes the daemon's guards.
	// False means another action already retired or resolved the escalation.
	RetireEscalationForRetry(ctx context.Context, auditID int64) (bool, error)
	// EnsureAgentName returns the agent's short name, generating one on
	// first sight (insert-if-absent only; renames stay operator-owned).
	EnsureAgentName(ctx context.Context, agentID string) (string, error)
	// SyncAgentTerminalID reconciles the stored herdr terminal id for an
	// agent row. Herdr reuses compact pane ids, so a differing live id means
	// a new terminal recycled the id: created_at resets so AGE reflects the
	// current session (name and history survive). Empty terminalID and
	// unknown agentID are no-ops. Returns reset=true when created_at moved.
	SyncAgentTerminalID(ctx context.Context, agentID, terminalID string) (bool, error)
	// HasOpenEscalation reports whether one of THIS node's agents has a
	// pending escalation — the reconcile guard. Node-scoped by construction:
	// an agent id is a herdr pane id and repeats on every machine sharing the
	// store, so a fleet-wide PendingEscalations filtered by agent id in Go
	// would let another machine's open question block this one's reconcile.
	HasOpenEscalation(ctx context.Context, agentID string) (bool, error)
	// UpsertNode records this daemon's heartbeat in the nodes table (label,
	// version, started, last seen). Only the daemon writes it.
	UpsertNode(ctx context.Context, n domain.NodeInfo) error

	// PublishRoster replaces the daemon's published view of the running herd.
	// Only the daemon writes it; the front ends read it instead of listing
	// agents themselves.
	PublishRoster(ctx context.Context, agents []domain.RosterAgent, now time.Time) error
	// UpsertRosterAgent records one agent from a transition, without claiming
	// the whole view is current — that is PublishRoster's job.
	UpsertRosterAgent(ctx context.Context, a domain.RosterAgent) error
	// SetRosterCwds records working directories for several agents in ONE
	// transaction — a cwd is read per agent, and the connection pool is small.
	SetRosterCwds(ctx context.Context, cwds map[string]domain.RosterCwd, readAt time.Time) error
	// PublishLocations replaces the workspace and tab display metadata. A nil
	// slice leaves that kind alone; an empty one clears it.
	PublishLocations(ctx context.Context, workspaces []domain.WorkspaceInfo,
		tabs []domain.TabInfo, now time.Time) error
	StageLLMRequest(ctx context.Context, r domain.LLMRequest) (int64, error)
	UpdateLLMRequestStatus(ctx context.Context, requestID, status string) error
	// UpdateLLMRequestContext fills the context_json of an already-staged
	// request, so the pending row can be staged synchronously (holding the
	// in-flight guard) and its context populated off-loop before get_context.
	UpdateLLMRequestContext(ctx context.Context, requestID, contextJSON string) error
	// ExpireStalePendingLLMRequests reclaims pending consult rows whose
	// outcome was never delivered, so they stop blocking the retry guard.
	ExpireStalePendingLLMRequests(ctx context.Context, cutoff time.Time) (int64, error)
	UpdateLLMDecisionStatus(ctx context.Context, id int64, status string) error
	// UpsertSignatureEmbedding stores the semantic identity (salient text +
	// vector) a signature was minted from.
	UpsertSignatureEmbedding(ctx context.Context, e domain.SignatureEmbedding) error
	// SaveSignatureSnapshot records the pane excerpt a signature was first
	// seen with (rule provenance; first sighting wins, later calls no-op).
	SaveSignatureSnapshot(ctx context.Context, signature, excerpt string, at time.Time) error

	// --- Unattended task hand-out ledger (auto_send_when_idle) ---
	// The ledger is what lets the idle sweep decide from CURRENT state instead
	// of trusting a past send: it records which "[-]" marks the daemon wrote,
	// and whether the agent handed the task was ever seen working afterwards.

	// RecordTaskReservation logs one hand-out and bumps that item's attempt
	// counter, atomically.
	RecordTaskReservation(ctx context.Context, r domain.TaskReservation) (int64, error)
	// RecordTaskHandoutAttempt bumps an item's attempt counter WITHOUT opening a
	// reservation. It exists for the delivery that never reached the agent: a
	// failed send rolls its "[-]" straight back to "[ ]", so there is no
	// hand-out to reclaim and no row to age — but the attempt still happened,
	// and without counting it nothing bounds re-offering the same item to the
	// same wedged pane on every sweep. It returns the count AFTER the bump so
	// the caller can apply the maxTaskHandouts ceiling without a racy re-read.
	RecordTaskHandoutAttempt(ctx context.Context, sourcePath, taskText string, at time.Time) (int, error)
	// OpenTaskReservations returns every recorded hand-out, oldest first.
	OpenTaskReservations(ctx context.Context) ([]domain.TaskReservation, error)
	// ConfirmTaskReservations stamps an agent's unconfirmed hand-outs as taken
	// up — called when herdr reports the agent working again, the only proof
	// the keystrokes landed. terminalID scopes it to the tenant the hand-out
	// was made to, so an agent recycled onto the same pane id cannot confirm
	// (and thereby strand) its predecessor's task; an empty id on either side
	// matches, as elsewhere in the terminal-identity checks.
	ConfirmTaskReservations(ctx context.Context, agentID, terminalID string, at time.Time) error
	// DeleteTaskReservation retires one ledger row.
	DeleteTaskReservation(ctx context.Context, id int64) error
	// TouchTaskReservations re-stamps unconfirmed hand-outs so a daemon restart
	// grants each a full grace window instead of reclaiming live work, up to
	// maxRestamps times — past that a row ages normally, so a restart loop
	// cannot renew the window forever.
	TouchTaskReservations(ctx context.Context, maxRestamps int, at time.Time) error
	// TaskHandoutAttempts reports how many times an item has been handed out.
	TaskHandoutAttempts(ctx context.Context, sourcePath, taskText string) (int, error)
	// ClearTaskHandouts forgets an item's attempt counter.
	ClearTaskHandouts(ctx context.Context, sourcePath, taskText string) error
}

// FrontendStore is the front-end (TUI/CLI) write surface plus shared reads.
type FrontendStore interface {
	// StampWatching records that a TUI on this node is watching the fleet
	// until the given time, so other nodes' daemons publish faster for it.
	StampWatching(ctx context.Context, until time.Time) error
	ReadStore

	// RecordTaskReservation / DeleteTaskReservation give an UNATTENDED
	// generated-task hand-out the same durable ownership the daemon's own
	// hand-outs have. Without a ledger row, a crash between marking the item
	// "[-]" and sending it leaves the task claimed with nothing to recover it:
	// the retry reads the item as already taken, gives up after the attempt
	// budget, and strands it. The operator's own confirm records nothing here
	// on purpose — a human is present to see the error and clear the marker.
	RecordTaskReservation(ctx context.Context, r domain.TaskReservation) (int64, error)
	DeleteTaskReservation(ctx context.Context, id int64) error

	// EnqueueAgentAction queues an action for the DAEMON to perform against a
	// live agent. Front ends do not touch herdr, so anything reaching a pane
	// goes through here; the caller nudges afterwards and polls the row for
	// the outcome, which is the only readback a reply-less socket allows.
	EnqueueAgentAction(ctx context.Context, a domain.AgentAction) (int64, error)
	// InsertCorrectionWithDelivery records a correction AND queues its
	// delivery in ONE transaction. Separate inserts would let a sweep landing
	// between them process the correction before the delivery exists, marking
	// it done with sent=0 so the post-action unblock check could never arm.
	InsertCorrectionWithDelivery(ctx context.Context, c domain.CorrectionRecord, a domain.AgentAction) (correctionID, actionID int64, err error)
	InsertCorrection(ctx context.Context, c domain.CorrectionRecord) (int64, error)
	// MarkCorrectionSent flags a recorded correction as delivered to the
	// agent. The DAEMON calls it once its own delivery succeeds — a front end
	// records the correction unsent and queues the delivery — so the
	// post-action unblock self-check is armed only for corrections that
	// actually reached the pane.
	MarkCorrectionSent(ctx context.Context, id int64) error
	// InsertLLMRetry queues a request to re-invoke the LLM on an escalation
	// whose consult failed/timed out; the daemon drains it on reload.
	InsertLLMRetry(ctx context.Context, auditID int64, now time.Time) (int64, error)
	InsertKillEvent(ctx context.Context, e domain.KillEvent) (int64, error)
	// RenameAgent gives an agent a new operator-chosen short name; target
	// may be the current name or the agent/pane id. Returns an error
	// wrapping ErrUnknownAgent when the target has no name row yet.
	RenameAgent(ctx context.Context, target, newName string) error
	// AssignAgentName upserts a name for an agent id the caller has
	// verified to be live (e.g. present in Herdr's agent list).
	AssignAgentName(ctx context.Context, agentID, name string) error
	// EnsureAgentName returns the agent's short name, generating one on
	// first sight. Front-ends use it to name live agents the daemon has
	// not observed yet (insert-if-absent; renames stay operator-owned).
	EnsureAgentName(ctx context.Context, agentID string) (string, error)
	// SetAgentDisabled changes the persistent operator-owned automation state.
	SetAgentDisabled(ctx context.Context, target string, disabled bool) error
	// SetAgentSnoozed changes the persistent operator-owned QUIET state: no
	// notices about the agent's QUEUE, everything about its SCREEN unchanged.
	// A separate switch from SetAgentDisabled, never a second meaning for it —
	// see the store method for what conflating them cost.
	SetAgentSnoozed(ctx context.Context, target string, snoozed bool) error
	// SetAgentWait records the AGENT's own bounded "I am deliberately busy
	// until then" (domain.AgentWait, #508); a zero until clears it. A third
	// switch beside disabled and snoozed, never a second meaning for either:
	// it expires on the clock and is NOT lifted by the transition to working,
	// because the flap that transition causes is exactly what it covers.
	SetAgentWait(ctx context.Context, target string, until time.Time, reason string) error
	// DeleteSignature removes one learned signature with its decision
	// history and error-retry row, returning the decision count. The daemon
	// may recreate the signature from an in-flight event; the recreated
	// state starts from zero, which is what deletion means.
	DeleteSignature(ctx context.Context, signature string) (int64, error)
	// UpsertSignature writes a signature's learning state. Front-ends use it
	// only for explicit operator commands (e.g. ResetGraduation) — never the
	// learning hot path, which the daemon owns.
	UpsertSignature(ctx context.Context, s domain.SignatureState) error
	// DismissEscalation flips one pending escalation to "dismissed" without
	// recording a correction; the audit row is kept (append-only, FR-020).
	// Errors when the record is not a pending escalation.
	DismissEscalation(ctx context.Context, auditID int64) error
	// ResolveEscalation atomically flips one pending escalation to "resolved",
	// returning whether it claimed the row (false when already resolved/
	// dismissed). Callers apply one-time side effects only on a true claim.
	ResolveEscalation(ctx context.Context, auditID int64) (bool, error)
	// DismissEscalationsBefore dismisses every pending escalation created
	// before cutoff on EVERY node, returning how many were dismissed. It spans
	// nodes because the queue it prunes does — the operator surfaces render the
	// unified list, and dismissing one row by id already crosses machines.
	DismissEscalationsBefore(ctx context.Context, cutoff time.Time) (int64, error)
	// DismissEscalationsBeforeOn is DismissEscalationsBefore for one node.
	DismissEscalationsBeforeOn(ctx context.Context, cutoff time.Time, nodeID string) (int64, error)
	ClearLearnedData(ctx context.Context) error
}

// ErrUnknownAgent reports a rename target with no name row yet; callers may
// verify the agent is live and use AssignAgentName instead.
var ErrUnknownAgent = errors.New("agent has no name record yet")

// MCPStore is the mcp subcommand's write surface plus shared reads.
type MCPStore interface {
	GetLLMRequest(ctx context.Context, requestID string) (*domain.LLMRequest, error)
	LatestPendingLLMRequest(ctx context.Context) (*domain.LLMRequest, error)
	InsertLLMDecision(ctx context.Context, d domain.LLMDecision) (int64, error)
}

// WaitDeclarer is the OPTIONAL capability behind the MCP declare_wait tool
// (domain.AgentWait, #508).
//
// Optional rather than a fourth MCPStore method, per the architecture rule on
// optional capabilities: the server type-asserts and refuses the tool with a
// reason when the store does not implement it, so every existing fake keeps
// compiling and a build without the capability degrades instead of failing to
// link. The real store satisfies it, and so does the sqlbridge handle every
// non-daemon process reaches a shared store through.
type WaitDeclarer interface {
	SetAgentWait(ctx context.Context, target string, until time.Time, reason string) error
}

// BatchDecisionReader is the OPTIONAL bulk form of ReadStore's two
// per-signature decision reads. A listing enriches every rule with its history
// and exact total, which through the single-signature calls is two round trips
// per rule — and the TUI runs that listing every 2 seconds, so at ~200 learned
// rules it was ~400 queries per refresh with nothing happening.
//
// Optional on purpose (see the architecture rule on optional capabilities):
// callers type-assert and fall back to the per-signature loop, so a store that
// does not implement it — any fake — keeps working, just slower. The two forms
// must agree: the map is keyed by signature, each slice is newest-first and
// capped exactly like DecisionsForSignature, and the counts are unwindowed
// totals exactly like CountDecisionsForSignature. A signature with no decisions
// is simply absent from either map.
//
// Both take the signatures to read RATHER than reading every row: the whole
// point is to cut per-refresh work, and an unbounded scan would trade a cost
// bounded by the listing's size for one that grows with total decision history.
// An empty slice means an empty result, not "everything".
type BatchDecisionReader interface {
	DecisionsForSignatures(ctx context.Context, signatures []string, limitPerSignature int) (map[string][]domain.DecisionRecord, error)
	CountDecisionsForSignatures(ctx context.Context, signatures []string) (map[string]int, error)
}

// ReadStore is the shared read surface.
type ReadStore interface {
	// AgentActionByID reads one queued action, nil when absent. Shared: the
	// daemon executes actions, the front ends poll this for the outcome.
	AgentActionByID(ctx context.Context, id int64) (*domain.AgentAction, error)
	// AgentTerminalID returns herdr's terminal identity for an agent as the
	// daemon last observed it, "" when unknown. Herdr reuses pane ids, so this
	// is what tells "same agent" from "new terminal on a recycled pane id".
	AgentTerminalID(ctx context.Context, agentID string) (string, error)
	// AgentTerminalIDOn is AgentTerminalID for an agent on any node — a reply
	// to another machine's escalation is checked against THAT machine's record.
	AgentTerminalIDOn(ctx context.Context, nodeID, agentID string) (string, error)
	// NodeID is this installation's identity (store.LoadNodeID): the value every
	// row it owns is stamped with, and the one the fleet views call "self".
	NodeID() string
	// ListNodes returns every installation sharing the store, this one included.
	ListNodes(ctx context.Context) ([]domain.NodeInfo, error)
	// The fleet reads, for the unified view: every node's rows, each keyed by
	// (node, agent) because pane ids repeat across machines.
	FleetRoster(ctx context.Context) ([]domain.RosterAgent, map[string]time.Time, error)
	FleetAgentNames(ctx context.Context) (map[domain.NodeAgent]string, error)
	DisabledAgentsAll(ctx context.Context) (map[domain.NodeAgent]bool, error)
	// SnoozedAgentsAll is SnoozedAgents across every node.
	SnoozedAgentsAll(ctx context.Context) (map[domain.NodeAgent]bool, error)
	// WaitingAgentsAll is WaitingAgents across every node.
	WaitingAgentsAll(ctx context.Context) (map[domain.NodeAgent]domain.AgentWait, error)
	FleetAgentStats(ctx context.Context) (map[domain.NodeAgent]domain.AgentStats, error)
	// LocationsOf is HerdrLocations for any node.
	LocationsOf(ctx context.Context, nodeID string) (map[string]domain.WorkspaceInfo, map[string]domain.TabInfo, error)
	// RemoteWatchers counts OTHER nodes with a TUI watching the fleet as of now.
	RemoteWatchers(ctx context.Context, now time.Time) (int, error)

	// LiveRoster returns the agents the daemon last published, plus when it
	// published them. A ZERO time means no daemon ever has, which is not the
	// same as "no agents are running" — callers acting on an agent's absence
	// must tell the two apart (domain.RosterFresh).
	LiveRoster(ctx context.Context) ([]domain.RosterAgent, time.Time, error)
	// HerdrLocations returns the published workspace and tab metadata. Either
	// map is nil when nothing of that kind has been published.
	HerdrLocations(ctx context.Context) (map[string]domain.WorkspaceInfo, map[string]domain.TabInfo, error)
	GetSignature(ctx context.Context, signature string) (*domain.SignatureState, error)
	DecisionsForSignature(ctx context.Context, signature string, limit int) ([]domain.DecisionRecord, error)
	// CountDecisionsForSignature counts ALL of a signature's decisions, with no
	// window — what a delete actually erases. Never derive that count from
	// DecisionsForSignature's capped slice.
	CountDecisionsForSignature(ctx context.Context, signature string) (int, error)
	// LatestKillEvent returns the newest row of the GLOBAL kill-switch stream
	// only (domain.KillScopeGlobal). kill_events also carries full
	// self-prompting toggles, and an implementation that returned the newest
	// row of ANY scope would answer "is automation halted" with an FSP toggle —
	// resuming a paused daemon the moment the mode is switched off. Test fakes
	// must filter too, or they pass a case that should fail.
	LatestKillEvent(ctx context.Context) (*domain.KillEvent, error)
	// LatestKillEventOn is LatestKillEvent for any node.
	LatestKillEventOn(ctx context.Context, nodeID string) (*domain.KillEvent, error)
	// KillEvents returns the merged automation history (both scopes), newest
	// first — what the Pause/Kill tab and `hap kill-history` render.
	KillEvents(ctx context.Context, limit int) ([]domain.KillEvent, error)
	AuditLog(ctx context.Context, limit int) ([]domain.AuditRecord, error)
	GetAudit(ctx context.Context, id int64) (*domain.AuditRecord, error)
	PendingEscalations(ctx context.Context) ([]domain.AuditRecord, error)
	// CountPendingEscalations counts pending escalations without fetching
	// the (pane-excerpt-heavy) rows.
	CountPendingEscalations(ctx context.Context) (int64, error)
	// CountPendingEscalationsOn counts one node's pending escalations.
	CountPendingEscalationsOn(ctx context.Context, nodeID string) (int64, error)
	// PendingEscalationExcerpts returns the pane excerpts of the escalations that
	// dedup a re-fire for this agent + agent type: every still-pending one (any
	// age) plus every originally-escalated ask whose answer was DELIVERED
	// (correction sent=1) at or after resolvedSince (measured from delivery time,
	// not raise time). So a genuinely-answered escalation suppresses its own stale
	// re-delivery, while a learn-only shadow confirmation still re-escalates and a
	// post-hoc correction of an autonomous action does not masquerade as one. The
	// excerpt comparison itself lives in domain.DuplicatesPendingEscalation.
	PendingEscalationExcerpts(ctx context.Context, agentID, agentType string, resolvedSince time.Time) ([]domain.PendingEscalation, error)
	UnprocessedCorrections(ctx context.Context) ([]domain.CorrectionRecord, error)
	// UnprocessedLLMRetries returns queued LLM-retry requests in order.
	UnprocessedLLMRetries(ctx context.Context) ([]domain.LLMRetry, error)
	// HasPendingLLMConsult reports whether a consult is still in flight for
	// the agent (a pending llm_requests row) — the retry concurrency guard.
	HasPendingLLMConsult(ctx context.Context, agentID string) (bool, error)
	// HasPendingLLMConsultOn is HasPendingLLMConsult for an agent on any node.
	HasPendingLLMConsultOn(ctx context.Context, nodeID, agentID string) (bool, error)
	GetAgentRate(ctx context.Context, agentID string) (*domain.AgentRate, error)
	GetErrorRetry(ctx context.Context, errorSignature string) (*domain.ErrorRetry, error)
	PendingLLMDecisions(ctx context.Context) ([]domain.LLMDecision, error)
	LLMDecisionByRequest(ctx context.Context, requestID string) (*domain.LLMDecision, error)
	// AgentNames returns every agent id → short name mapping.
	AgentNames(ctx context.Context) (map[string]string, error)
	// AgentDisabled reports whether automation is disabled for one agent id.
	AgentDisabled(ctx context.Context, agentID string) (bool, error)
	// DisabledAgents returns all disabled agent ids for operator-facing views.
	DisabledAgents(ctx context.Context) (map[string]bool, error)
	// AgentSnoozed reports whether queue notices are silenced for one agent id.
	AgentSnoozed(ctx context.Context, agentID string) (bool, error)
	// SnoozedAgents returns all snoozed agent ids for operator-facing views.
	SnoozedAgents(ctx context.Context) (map[string]bool, error)
	// AgentWaitFor returns one agent's declared wait, zero when it has none.
	// A LAPSED wait comes back as stored: whether it still stands is a
	// question about now, which the caller's clock answers.
	AgentWaitFor(ctx context.Context, agentID string) (domain.AgentWait, error)
	// WaitingAgents returns every agent carrying a declared wait, lapsed ones
	// included, for operator-facing views.
	WaitingAgents(ctx context.Context) (map[string]domain.AgentWait, error)
	// ClearAgentSnoozeIfSet lifts a snooze and reports whether one was lifted.
	// Conditional on purpose: it runs on every transition to working, and an
	// unconditional write would arm the turso push debounce on every turn
	// boundary of every working agent.
	ClearAgentSnoozeIfSet(ctx context.Context, agentID string) (bool, error)
	// AgentStats returns lifetime per-agent counters keyed by agent/pane id,
	// including agents with zero recorded events (so their FirstSeen shows).
	AgentStats(ctx context.Context) (map[string]domain.AgentStats, error)
	// ResolveAgent maps a short name or agent/pane id to the agent id.
	ResolveAgent(ctx context.Context, target string) (string, error)
	// ListSignatures returns learning state rows, newest-updated first;
	// zero-valued filter fields are ignored. MinConfidence is NOT applied here
	// and an implementation MUST NOT try: it filters the live score, which only
	// the listing front-end can compute (it holds the history). Filtering on the
	// stored cached_confidence snapshot instead is a real bug that shipped once —
	// it drifts both ways, so it drops live-confident rules and keeps
	// contradictory ones. See domain.SignatureFilter.
	ListSignatures(ctx context.Context, f domain.SignatureFilter) ([]domain.SignatureState, error)
	// ResolveSignature expands a unique signature prefix to the full key,
	// erroring on no match or ambiguity.
	ResolveSignature(ctx context.Context, prefix string) (string, error)
	// LatestAuditForSignature returns the newest audit row for a signature,
	// or nil when none exists.
	LatestAuditForSignature(ctx context.Context, signature string) (*domain.AuditRecord, error)
	// LatestAuditsForSignatures returns the newest audit row per signature
	// (keyed by signature) for all signatures with audit history — one batched
	// query replacing N LatestAuditForSignature calls in the Rules listing.
	// Each record carries only ID, NodeID, Signature, Status, Action and
	// CreatedAt: it runs for every rule on each TUI refresh, and the full rows
	// (pane excerpts, LLM output) were most of that refresh's cost.
	LatestAuditsForSignatures(ctx context.Context) (map[string]*domain.AuditRecord, error)
	// ListSignatureEmbeddings returns every stored semantic identity row
	// (all models), for rebuilding the in-memory match index.
	ListSignatureEmbeddings(ctx context.Context) ([]domain.SignatureEmbedding, error)
	// CountSignatureEmbeddings reports how many semantic identity rows exist.
	CountSignatureEmbeddings(ctx context.Context) (int64, error)
	// CountSignaturesByMode reports how many learned rules are in the given
	// mode (domain.ModeAutonomous counts graduated rules).
	CountSignaturesByMode(ctx context.Context, mode string) (int64, error)
	// CountStaleSignatureEmbeddings counts rows a re-embed under the given
	// model id would rewrite (other-model vectors and text-only rows).
	// Rows below minSalientChars are excluded: they are vectorless on purpose
	// (see domain.EmbeddableSalient), so counting them would report drift that
	// no re-embed could ever clear.
	CountStaleSignatureEmbeddings(ctx context.Context, model string, minSalientChars int) (int64, error)
	// GetSignatureSnapshot returns the pane excerpt a signature was first
	// seen with, or "" when none was captured (pre-snapshot rules).
	GetSignatureSnapshot(ctx context.Context, signature string) (string, error)
	// ListSignatureSnapshots returns every stored pane excerpt — the RAW
	// screens, for a search that must see the literal text the masked salient
	// in signature_embeddings has already replaced with placeholders.
	ListSignatureSnapshots(ctx context.Context) ([]domain.SignatureSnapshot, error)
}

// Clock abstracts time for deterministic tests.
type Clock interface {
	Now() time.Time
}

// SystemClock is the production clock.
type SystemClock struct{}

// Now returns the current wall-clock time.
func (SystemClock) Now() time.Time { return time.Now() }
