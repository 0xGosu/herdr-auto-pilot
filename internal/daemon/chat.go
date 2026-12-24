package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

const (
	// chatWakeCooldown is the least time between two wakes of one agent. It is
	// what keeps two agents that mention each other from prompting each other
	// as fast as they can answer; mentions in between are coalesced, not lost.
	chatWakeCooldown = 2 * time.Minute
	// chatEveryoneCooldown is the least time between two @channel wakes of one
	// channel. Longer, because one message can start the whole herd.
	chatEveryoneCooldown = 10 * time.Minute
	// chatOrchestratorHourly is how many wakes the orchestrator gets in any one
	// hour. The cooldown only paces a loop of two agents answering each other;
	// for every other agent the automatic-prompt limits end it, but those do
	// not apply to the orchestrator (chatWakeHeld). Mentions over the cap wait
	// and share the next wake.
	chatOrchestratorHourly = 10
	// chatScanBatch bounds one pass over new messages.
	chatScanBatch = 200
	// chatAfterSend holds a wake back while hap's own last keystrokes to the
	// agent may not have shown up in its status yet.
	chatAfterSend = 30 * time.Second
)

// chatMachine is this machine's name in a sender and in "@agent@machine".
func (d *Daemon) chatMachine() string {
	cfg, _, _ := d.snapshot()
	host, _ := os.Hostname()
	return domain.ChatMachine(cfg.Database.NodeLabel, host, d.opt.Store.NodeID())
}

// processChat turns new messages into wakes and wakes the agents that are free
// for one. agents is the sweep's listing; nil means a nudge, one per message
// posted, which must stay cheap on this loop: it asks herdr about nothing
// unless a message brought a NEW wake. A wake that was held back waits for the
// sweep.
//
// Two steps with a table between them, because a mention outlives the moment it
// is made: the agent may be busy, snoozed or paused for hours, and each
// mention must wake it at most once across a daemon restart.
func (d *Daemon) processChat(ctx context.Context, agents []domain.AgentTransition) {
	cfg, _, _ := d.snapshot()
	if d.opt.Chat == nil || !cfg.Chat.Enabled {
		return
	}
	nudged := agents == nil
	list := func() ([]domain.AgentTransition, error) {
		if agents != nil {
			return agents, nil
		}
		live, err := d.opt.Herdr.ListAgents(ctx)
		if err != nil {
			return nil, err
		}
		agents = live
		return agents, nil
	}
	if err := d.scanChat(ctx, cfg.Chat.WakeOnMention, list); err != nil {
		slog.Warn("chat: new messages could not be searched for mentions; will retry", "error", err)
		return
	}
	if !cfg.Chat.WakeOnMention {
		return
	}
	if err := d.wakeMentioned(ctx, nudged, list); err != nil {
		slog.Warn("chat: mentioned agents could not be woken; will retry", "error", err)
	}
}

// chatWakeKey is one wake: a message and the agent it mentions.
type chatWakeKey struct {
	seq   int64
	agent string
}

type agentLister func() ([]domain.AgentTransition, error)

// scanChat records who each new message mentions on this machine. With waking
// off it only moves the cursor, so turning it on later does not wake the herd
// for a week of old messages.
func (d *Daemon) scanChat(ctx context.Context, wake bool, list agentLister) error {
	for {
		msgs, err := d.opt.Chat.Unscanned(ctx, chatScanBatch)
		if err != nil || len(msgs) == 0 {
			return err
		}
		var wakes []domain.ChatWake
		if wake {
			if wakes, err = d.chatWakes(ctx, msgs, list); err != nil {
				return err
			}
		}
		if err := d.opt.Chat.RecordScan(ctx, msgs[len(msgs)-1].Seq, wakes); err != nil {
			return err
		}
		if len(msgs) < chatScanBatch {
			return nil
		}
	}
}

func (d *Daemon) chatWakes(ctx context.Context, msgs []domain.ChatMessage, list agentLister) ([]domain.ChatWake, error) {
	var out []domain.ChatWake
	var names map[string]string
	now, machine, self := d.opt.Clock.Now(), d.chatMachine(), d.opt.Store.NodeID()
	lastEveryone := map[string]time.Time{}
	for _, m := range msgs {
		said := domain.ParseChatMentions(m.Body, machine)
		if said.None() {
			continue
		}
		agents, err := list()
		if err != nil {
			return nil, err
		}
		if names == nil {
			if names, err = d.opt.Store.AgentNames(ctx); err != nil {
				return nil, err
			}
		}
		var members map[string]string
		var due time.Time
		if said.Everyone {
			if members, err = d.opt.Chat.Members(ctx, m.Channel); err != nil {
				return nil, err
			}
			last, ok := lastEveryone[m.Channel]
			if !ok {
				if last, err = d.opt.Chat.LastChannelWake(ctx, m.Channel); err != nil {
					return nil, err
				}
			}
			due = nextEveryoneWake(last, now)
			lastEveryone[m.Channel] = due
		}
		// Every machine's orchestrator has the same name, and waking one steers
		// a herd: only its full name means this one. Recorded whether or not its
		// session is there now, because hap brings it back.
		if d.awaitsOrchestrator(agents, names) && containsFold(said.Full, domain.OrchestratorAgentName) &&
			(m.NodeID != self || m.Agent != domain.OrchestratorAgentName) {
			out = append(out, domain.ChatWake{Seq: m.Seq, Channel: m.Channel,
				AgentID: domain.OrchestratorAgentName, Sender: m.Sender(), DueAt: now})
		}
		for _, a := range agents {
			if d.isOrchestrator(a) {
				continue
			}
			name := names[a.AgentID]
			if name == "" || (m.NodeID == self && m.Agent == name) {
				continue // nobody wakes itself
			}
			w := domain.ChatWake{Seq: m.Seq, Channel: m.Channel, AgentID: a.AgentID,
				TerminalID: a.TerminalID, Sender: m.Sender(), DueAt: now}
			switch terminal, in := members[a.AgentID]; {
			case containsFold(said.Names, name):
			case in && sameTerminal(terminal, a.TerminalID):
				w.DueAt, w.Everyone = due, true
			default:
				continue
			}
			out = append(out, w)
		}
	}
	return out, nil
}

// awaitsOrchestrator reports that this machine has an orchestrator, or will once
// full self-prompting is on. An agent of that name hap has not adopted is still
// an ordinary agent, woken as one: a second wake would repeat the mention to it
// once adopted.
func (d *Daemon) awaitsOrchestrator(agents []domain.AgentTransition, names map[string]string) bool {
	if d.orchestratorIdentity().Known() {
		return true
	}
	cfg, _, _ := d.snapshot()
	return cfg.FullSelfPrompting.OrchestratorConfigured() &&
		!slices.ContainsFunc(agents, func(a domain.AgentTransition) bool {
			return names[a.AgentID] == domain.OrchestratorAgentName
		})
}

// chatKey is what a's wakes are kept under: its agent id, but the NAME of the
// orchestrator, whose session hap may replace while a mention waits for it.
func (d *Daemon) chatKey(a domain.AgentTransition) string {
	if d.isOrchestrator(a) {
		return domain.OrchestratorAgentName
	}
	return a.AgentID
}

// nextEveryoneWake is when an @channel sent now may wake the channel, given
// when the last one did or, being held back itself, is about to. One still to
// come covers this message too.
func nextEveryoneWake(last, now time.Time) time.Time {
	switch {
	case last.IsZero() || !now.Before(last.Add(chatEveryoneCooldown)):
		return now
	case last.After(now):
		return last
	default:
		return last.Add(chatEveryoneCooldown)
	}
}

func containsFold(names []string, name string) bool {
	for _, n := range names {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// sameTerminal treats an id nobody observed as a match, like
// terminalStillMatches: only a positive difference is another agent.
func sameTerminal(a, b string) bool { return a == "" || b == "" || a == b }

// wakeMentioned queues a wake for each agent that has one due and is free for
// it, and runs the queue. An agent that is not free keeps its wakes.
// onlyNew stops it unless one of the wakes was not here at the last look.
func (d *Daemon) wakeMentioned(ctx context.Context, onlyNew bool, list agentLister) error {
	pending, err := d.opt.Chat.PendingWakes(ctx)
	if err != nil {
		return err
	}
	seen, fresh := make(map[chatWakeKey]bool, len(pending)), false
	for _, w := range pending {
		k := chatWakeKey{w.Seq, w.AgentID}
		seen[k] = true
		fresh = fresh || !d.chatWakesSeen[k]
	}
	d.chatWakesSeen = seen
	if len(pending) == 0 || (onlyNew && !fresh) {
		return nil
	}
	agents, err := list()
	if err != nil {
		return err
	}
	now := d.opt.Clock.Now()
	queued := false
	for _, a := range agents {
		key := d.chatKey(a)
		if key != a.AgentID {
			if err := d.adoptWakes(ctx, pending, a, key); err != nil {
				return err
			}
		}
		due, stale := dueWakes(pending, key, a.TerminalID, now)
		if len(stale) > 0 {
			if err := d.opt.Chat.ClaimWakes(ctx, key, stale, time.Time{}); err != nil {
				return err
			}
		}
		if len(due) == 0 {
			continue
		}
		if why := d.chatWakeHeld(ctx, a, now); why != "" {
			slog.Debug("chat: a mentioned agent is not free to be woken", "agent", a.AgentID, "reason", why)
			continue
		}
		if err := d.chatComposerRefusal(ctx, a); err != nil {
			slog.Debug("chat: a mentioned agent is not free to be woken", "agent", a.AgentID, "reason", err)
			continue
		}
		if _, err := d.opt.Store.EnqueueAgentAction(ctx, domain.AgentAction{
			Kind: domain.AgentActionChatWake, Target: a.AgentID, TerminalID: a.TerminalID,
			Author: "daemon", CreatedAt: now,
		}); err != nil {
			return err
		}
		queued = true
	}
	if queued {
		d.processAgentActions(ctx)
	}
	return nil
}

// adoptWakes moves the mentions that waited for a under its agent id to key, in
// the log and in pending: they were made before hap adopted the session as the
// orchestrator. Done on sight, not on adoption, so a daemon that dies between
// the two loses nothing.
func (d *Daemon) adoptWakes(ctx context.Context, pending []domain.ChatWake, a domain.AgentTransition, key string) error {
	mine := func(w domain.ChatWake) bool {
		return w.AgentID == a.AgentID && sameTerminal(w.TerminalID, a.TerminalID)
	}
	var seqs []int64
	for _, w := range pending {
		if mine(w) {
			seqs = append(seqs, w.Seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	if err := d.opt.Chat.MoveWakes(ctx, a.AgentID, key, seqs); err != nil {
		return err
	}
	for i := range pending {
		if mine(pending[i]) {
			pending[i].AgentID, pending[i].TerminalID = key, ""
		}
	}
	return nil
}

// dueWakes splits out the wakes kept under key (chatKey) that are due now, and
// the seqs of those meant for a previous tenant of the agent's pane.
func dueWakes(pending []domain.ChatWake, key, terminal string, now time.Time) (due []domain.ChatWake, stale []int64) {
	for _, w := range pending {
		switch {
		case w.AgentID != key:
		case !sameTerminal(w.TerminalID, terminal):
			stale = append(stale, w.Seq)
		case !w.DueAt.After(now):
			due = append(due, w)
		}
	}
	return due, stale
}

// chatWakeHeld says why the agent may not be woken now, "" when it may. Every
// answer it cannot read holds the wake back: this ends in keystrokes.
//
// It reads herdr's status and the store only; whether the SCREEN is free is
// chatComposerRefusal's question.
func (d *Daemon) chatWakeHeld(ctx context.Context, a domain.AgentTransition, now time.Time) string {
	if !autoSendParked(a.Status) {
		return "it is " + a.Status
	}
	orchestrator := d.isOrchestrator(a)
	if orchestrator {
		if why := d.orchestratorChatHeld(); why != "" {
			return why
		}
	}
	if d.paneBusy(a.AgentID) {
		return "hap is already working in its pane"
	}
	d.mu.RLock()
	sent := d.lastAutoSend[a.AgentID]
	d.mu.RUnlock()
	if now.Sub(sent) < chatAfterSend {
		return "hap has just typed into its pane"
	}
	if last, err := d.opt.Chat.LastWake(ctx, d.chatKey(a)); err != nil || now.Sub(last) < chatWakeCooldown {
		return "it was woken a moment ago"
	}
	if kill, err := d.opt.Store.LatestKillEvent(ctx); err != nil || domain.KillStateActive(kill) {
		return "hap is paused"
	}
	// Neither says anything about the orchestrator: hap disables its pane itself,
	// to keep every other path out, and a snooze would never lift, because no
	// event of its is ingested.
	if !orchestrator {
		if off, err := d.opt.Store.AgentDisabled(ctx, a.AgentID); err != nil || off {
			return "it is disabled"
		}
		if off, err := d.opt.Store.AgentSnoozed(ctx, a.AgentID); err != nil || off {
			return "it is snoozed"
		}
	}
	if wait, err := d.opt.Store.AgentWaitFor(ctx, a.AgentID); err != nil || wait.Active(now) {
		return "it declared a wait"
	}
	// A hand-out is confirmed by the agent STARTING TO WORK, so a wake typed
	// into one whose task never arrived would confirm it and strand the item.
	if _, claimed := d.autoTaskClaimFor(a.AgentID); claimed {
		return "hap is handing it a task"
	}
	open, err := d.opt.Store.OpenTaskReservations(ctx)
	if err != nil || slices.ContainsFunc(open, func(r domain.TaskReservation) bool {
		return r.AgentID == a.AgentID && r.ConfirmedAt.IsZero()
	}) {
		return "it has not started the task it was handed"
	}
	if orchestrator {
		// Its counter would never restart: only an ingested event does that,
		// and none of its is. This is what bounds it instead.
		if n, err := d.opt.Chat.WakesSince(ctx, d.chatKey(a), now.Add(-time.Hour)); err != nil || n >= chatOrchestratorHourly {
			return "it was woken as often as it may be in one hour"
		}
		return ""
	}
	cfg, _, _ := d.snapshot()
	if !d.limitsInert(ctx, cfg) {
		if rate, err := d.opt.Store.GetAgentRate(ctx, a.AgentID); err != nil || rate.Paused {
			return "its automation is rate-paused"
		} else if ok, _ := domain.CheckRate(*rate, now, domain.RateLimits{
			MaxConsecutive: cfg.Limits.MaxConsecutiveAutoPrompts, MaxPerMinute: cfg.Limits.MaxAutoPromptsPerMinute,
		}, false); !ok {
			return "it reached the automatic prompt limit"
		}
	}
	return ""
}

// orchestratorChatHeld says why a mention must not reach the orchestrator yet,
// "" when it may. Its session is told to do nothing while full self-prompting is
// off, so a mention waits for the mode, and for the brief or the message that
// wakes the session, which must be read first — until hap gives up sending that
// one, since a mention is then the only thing that can still reach the session.
//
// An ADOPTED session (one hap did not start) is woken too: nothing else of hap's
// is typed into it, but here someone addressed it by name.
//
// It asks for no pass in flight because a pass types into the same pane off the
// select loop. One only ever STARTS on that loop, where a chat wake is typed too.
func (d *Daemon) orchestratorChatHeld() string {
	cfg, _, _ := d.snapshot()
	if !d.orchestratorModeOn(cfg) {
		return "full self-prompting is off, so the orchestrator is standing down"
	}
	d.orch.mu.Lock()
	defer d.orch.mu.Unlock()
	id := d.orch.id
	switch {
	case d.orch.running:
		return "hap is setting the orchestrator up"
	case !id.Briefed && id.BriefAttempts < orchestratorBriefAttempts:
		return "the orchestrator has not had its brief"
	case orchestratorNudgeOwed(id, false):
		return "the orchestrator has not been told to resume"
	}
	return ""
}

// chatComposerRefusal proves from the screen that typed text would be a new
// message to the agent, with one visible read.
//
// It is stricter than composerRefusal, which runs behind the classifier: a wake
// is decided from herdr's status alone, and herdr reports several standing
// forms idle. So the classifier is asked here, Claude must show its composer,
// and a pane that cannot be read is a refusal.
func (d *Daemon) chatComposerRefusal(ctx context.Context, a domain.AgentTransition) error {
	pane, err := d.readVisible(ctx, a.PaneID, d.opt.PaneReadLines)
	if err != nil {
		return fmt.Errorf("its pane could not be read: %w", err)
	}
	if d.isOrchestrator(a) {
		// The proof its brief is sent on. Not the classifier, which its
		// transcript, full of other agents' prompts, would mislead.
		if sess, ok := domain.ClaudeSessionFromPane(pane); !ok || !sess.ComposerEmpty {
			return errors.New("the orchestrator's composer is not free")
		}
		return nil
	}
	if domain.ClaudeFolderTrustStanding(a.AgentType, pane) {
		return errClaudeFolderTrust
	}
	if domain.IsAgy(a.AgentType) && !domain.AgyComposerReady(pane) {
		return errAgyComposerNotReady
	}
	if typing, known := domain.OperatorTyping(a.AgentType, pane); known && typing {
		return errOperatorTyping
	}
	if strings.EqualFold(a.AgentType, "claude") && !domain.ClaudeComposerReady(pane) {
		return errors.New("no Claude composer is on screen")
	}
	if strings.EqualFold(a.AgentType, "codex") {
		if _, standing := domain.CodexErrorForm(pane); standing {
			return errors.New("codex is standing at an error screen")
		}
	}
	_, _, classifier := d.snapshot()
	switch s := classifier.Classify(a.AgentType, a.Status, pane); s.Type {
	case domain.SituationIdle, domain.SituationError:
		// Error here is a rule matching ordinary output of a finished turn; the
		// error screens that hold the composer were refused above.
		return nil
	default:
		return fmt.Errorf("a prompt is on screen (%s)", s.Type)
	}
}

// chatWakeAction is the chat_wake executor. It asks everything again, live: the
// row may have waited behind another action, or survived a restart.
func (d *Daemon) chatWakeAction(ctx context.Context, a domain.AgentAction) (string, error) {
	if d.opt.Chat == nil {
		return "", errors.New("chat is not available in this daemon")
	}
	cfg, _, _ := d.snapshot()
	if !cfg.Chat.Enabled || !cfg.Chat.WakeOnMention {
		return "", errors.New("waking on a mention was turned off")
	}
	live, ok := d.liveAgentFor(ctx, a.Target)
	if !ok {
		return "", fmt.Errorf("agent %s is no longer live", a.Target)
	}
	if !sameTerminal(a.TerminalID, live.TerminalID) {
		return "", fmt.Errorf("pane %s now holds a different agent", a.Target)
	}
	now := d.opt.Clock.Now()
	if why := d.chatWakeHeld(ctx, live, now); why != "" {
		return "", fmt.Errorf("agent %s was not woken: %s", a.Target, why)
	}
	pending, err := d.opt.Chat.PendingWakes(ctx)
	if err != nil {
		return "", err
	}
	key := d.chatKey(live)
	due, _ := dueWakes(pending, key, live.TerminalID, now)
	line, seqs := domain.ChatWakeLine(due)
	if line == "" {
		return "", nil // it read the channel meanwhile
	}
	if d.neverAutoMatch(live.AgentType, line) {
		// The same text would be refused every time, so the wakes go too.
		slog.Info("chat: a wake was refused by a never-auto pattern", "agent", live.AgentID, "line", line)
		return "", errors.Join(errors.New("the wake line matches a never-auto pattern"),
			d.opt.Chat.ClaimWakes(ctx, key, seqs, time.Time{}))
	}

	if d.isOrchestrator(live) {
		// Its pane is disabled on purpose, so the barrier below would refuse.
		return "", d.typeChatWake(ctx, a.ID, live, key, line, seqs, now)
	}
	// Inside the per-agent lifecycle barrier, like every other delivery.
	var inner error
	disabled, err := d.opt.Store.WithAgentAutomation(ctx, live.AgentID, func() {
		inner = d.typeChatWake(ctx, a.ID, live, key, line, seqs, now)
	})
	switch {
	case err != nil:
		return "", err
	case disabled:
		return "", fmt.Errorf("agent %s is disabled for automation", a.Target)
	}
	return "", inner
}

func (d *Daemon) typeChatWake(ctx context.Context, actionID int64, a domain.AgentTransition,
	key, line string, seqs []int64, now time.Time) error {

	if !d.acquirePane(a.AgentID) {
		return errors.New("hap is already working in its pane")
	}
	defer d.releasePane(a.AgentID)
	// The last look before the keystrokes.
	if err := d.chatComposerRefusal(ctx, a); err != nil {
		return err
	}
	auditID, err := d.opt.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: a.AgentID, AgentType: a.AgentType, Trigger: domain.TriggerChatMention,
		SituationType: domain.SituationIdle, Action: domain.AuditActionAutoPrefix + line, Input: line,
		Rationale: "the agent was mentioned in a chat channel while idle",
		Status:    "auto", CreatedAt: now,
	})
	if err != nil {
		return fmt.Errorf("nothing was sent because its audit record could not be written: %w", err)
	}
	// Both before the send: a daemon that dies past this point must neither
	// replay the row nor wake the agent for the same mention again.
	if err := d.opt.Store.MarkAgentActionSideEffect(ctx, actionID, now); err != nil {
		d.opt.Store.UpdateAuditStatus(ctx, auditID, domain.AuditStatusIgnored)
		return fmt.Errorf("recording the delivery attempt: %w", err)
	}
	if err := d.opt.Chat.ClaimWakes(ctx, key, seqs, now); err != nil {
		d.opt.Store.UpdateAuditStatus(ctx, auditID, domain.AuditStatusIgnored)
		return fmt.Errorf("claiming the mention: %w", err)
	}
	if err := ports.SendToAgent(ctx, d.opt.Herdr, a.PaneID, a.AgentType, line); err != nil {
		d.opt.Store.UpdateAuditStatus(ctx, auditID, domain.AuditStatusIgnored)
		return fmt.Errorf("typing the wake: %w", err)
	}
	d.noteTyped(a.AgentID, now)
	if !d.isOrchestrator(a) {
		d.advanceAutoPromptRate(ctx, a.AgentID, false, now)
	} else if n, err := d.opt.Chat.WakesSince(ctx, key, now.Add(-time.Hour)); err == nil && n >= chatOrchestratorHourly {
		slog.Warn("chat: the orchestrator was woken as often as it may be in one hour; further mentions wait. "+
			"Is it answering another agent in a loop?", "wakes", n, "last", line)
	}
	slog.Info("chat: woke a mentioned agent", "agent", a.AgentID, "messages", len(seqs))
	return nil
}

// noteTyped starts chatAfterSend for the agent.
func (d *Daemon) noteTyped(agentID string, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastAutoSend[agentID] = now
}
