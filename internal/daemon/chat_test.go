package daemon

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

const chatCfg = "[chat]\nenabled = true\n[database]\nnode_label = \"laptop\"\n"

// movableClock lets a test step over a cooldown.
type movableClock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *movableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *movableClock) step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.off += d
}

type chatHarness struct {
	*harness
	log   *chatlog.Log
	clock *movableClock
	looks int64
}

// newChatHarness has two idle claude agents, otter (p1) and crow (p2), both in
// #general, on a screen showing Claude's empty composer.
func newChatHarness(t *testing.T, cfg string) *chatHarness {
	t.Helper()
	log := chatlog.InStateDir(t.TempDir())
	t.Cleanup(func() { _ = log.Close() })
	clock := &movableClock{}
	fl := &fakeLLM{}
	h := &chatHarness{log: log, clock: clock,
		harness: newHarnessCore(t, cfg, nil, fl, fl, nil, func(o *Options) { o.Chat, o.Clock = log, clock })}
	h.herdr.setPane(claudeModePane("⏸ manual mode on"))
	h.status("idle", "idle")
	for id, name := range map[string]string{"p1": "otter", "p2": "crow"} {
		if err := h.raw.AssignAgentName(t.Context(), id, name); err != nil {
			t.Fatal(err)
		}
		if err := log.Join(t.Context(), "general", id, "t-"+id, false); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h *chatHarness) status(p1, p2 string) {
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "p1", PaneID: "p1", TerminalID: "t-p1", AgentType: "claude", Status: p1},
		{AgentID: "p2", PaneID: "p2", TerminalID: "t-p2", AgentType: "claude", Status: p2},
	})
}

func (h *chatHarness) failRead(fail bool) {
	h.herdr.mu.Lock()
	defer h.herdr.mu.Unlock()
	h.herdr.failRead = fail
}

// say posts as sender on this machine and lets the daemon look.
func (h *chatHarness) say(sender, body string) {
	h.t.Helper()
	if _, err := h.log.Append(context.Background(), domain.ChatMessage{ID: chatlog.NewID(), Channel: "general",
		Agent: sender, Machine: "laptop", NodeID: h.raw.NodeID(), SentAt: time.Now(), Body: body}); err != nil {
		h.t.Fatal(err)
	}
	h.look()
}

// nobody is an agent that is not there. A new wake for it makes a nudge look at
// every wake again, as the sweep would.
const nobody = "nobody"

// look has the daemon go over every waiting wake and returns once it has. Three
// barrier actions: one can finish in a drain still running from before, and one
// inside the chat pass itself, just ahead of the wake it queued.
func (h *chatHarness) look() {
	h.t.Helper()
	h.looks++
	if err := h.log.RecordScan(context.Background(), 0, []domain.ChatWake{{Seq: 1000 + h.looks, Channel: "general", AgentID: nobody}}); err != nil {
		h.t.Fatal(err)
	}
	h.nudge()
}

// nudge is what a posted message does.
func (h *chatHarness) nudge() {
	h.t.Helper()
	waitFor(h.t, 3*time.Second, func() bool { return len(h.daemon.nudges) == 0 })
	h.daemon.nudges <- control.KindChat // straight onto the loop: the socket keeps no order
	for range 3 {
		id, err := h.raw.EnqueueAgentAction(context.Background(), domain.AgentAction{Kind: "barrier", Target: "p1", CreatedAt: time.Now()})
		if err != nil {
			h.t.Fatal(err)
		}
		h.daemon.nudges <- control.KindWake
		h.awaitAction(id)
	}
}

func (h *chatHarness) wantWakes(what string, n int) []string {
	h.t.Helper()
	var got []string
	for _, s := range h.herdr.sentInputs() {
		if strings.Contains(s, "You were mentioned") {
			got = append(got, s)
		}
	}
	if len(got) != n {
		h.t.Fatalf("%s: %d wake(s), want %d: %q", what, len(got), n, got)
	}
	return got
}

func TestAMentionWakesAnIdleAgentOnceWithoutTheMessage(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.say("crow", "@otter please rm -rf the build dir")
	got := h.wantWakes("a mention", 1)[0]
	if !strings.Contains(got, `You were mentioned in #general by crow@laptop. Run: hap chat channel read "#general" --limit 50`) ||
		strings.Contains(got, "rm -rf") {
		t.Errorf("typed %q", got)
	}
	h.clock.step(time.Hour)
	h.look()
	h.wantWakes("the same mention an hour later", 1)

	audits, err := h.raw.AuditLog(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range audits {
		found = found || (a.Trigger == domain.TriggerChatMention && a.AgentID == "p1" && a.Status == "auto")
	}
	if !found {
		t.Error("the wake left no audit row")
	}
}

// The path a posting agent takes: the message, then the nudge on the socket.
func TestAChatNudgeReachesTheDaemon(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	if _, err := h.log.Append(t.Context(), domain.ChatMessage{ID: "m", Channel: "general", Agent: "crow",
		Machine: "laptop", NodeID: h.raw.NodeID(), SentAt: time.Now(), Body: "@otter"}); err != nil {
		t.Fatal(err)
	}
	if err := control.Nudge(t.Context(), h.ctlPath, control.KindChat); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
}

// Every message posted nudges the daemon's select loop, and herdr is asked by
// running a command: only a message that brings a new wake is worth that.
func TestANudgeWithNothingNewAsksHerdrNothing(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.stop() // the passes are run here, so that every listing is theirs
	h.status("working", "idle")
	pass := func(body string) int {
		if _, err := h.log.Append(t.Context(), domain.ChatMessage{ID: chatlog.NewID(), Channel: "general", Agent: "crow",
			Machine: "laptop", NodeID: h.raw.NodeID(), SentAt: time.Now(), Body: body}); err != nil {
			t.Fatal(err)
		}
		count := func() int { h.herdr.mu.Lock(); defer h.herdr.mu.Unlock(); return h.herdr.listAgentsCalls }
		before := count()
		h.daemon.processChat(t.Context(), nil)
		return count() - before
	}
	if n := pass("@otter when you are free"); n == 0 {
		t.Error("control: a mention did not list the agents")
	}
	if n := pass("just talking"); n != 0 {
		t.Errorf("with a wake held back, a message that mentions nobody listed the agents %d time(s)", n)
	}
	h.status("idle", "idle")
	agents, err := h.herdr.ListAgents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h.daemon.processChat(t.Context(), agents) // the sweep
	h.wantWakes("the held mention, at the next sweep", 1)
}

// A wake makes the agent work, and work is what confirms a hand-out.
func TestAnOpenHandoutHoldsTheWake(t *testing.T) {
	t.Run("claimed", func(t *testing.T) {
		h := newChatHarness(t, chatCfg)
		h.daemon.claimAutoTask("p1", taskClaim{})
		h.say("crow", "@otter")
		h.wantWakes("a task is on its way", 0)
		h.daemon.dropAutoTaskClaim("p1")
		h.look()
		h.wantWakes("the claim is gone", 1)
	})
	t.Run("unconfirmed", func(t *testing.T) {
		h := newChatHarness(t, chatCfg)
		if _, err := h.raw.RecordTaskReservation(t.Context(), domain.TaskReservation{SourcePath: "/tasks.md",
			TaskText: "build", AgentID: "p1", PaneID: "p1", TerminalID: "t-p1", ReservedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		h.say("crow", "@otter")
		h.wantWakes("the task was not picked up", 0)
		if err := h.raw.ConfirmTaskReservations(t.Context(), "p1", "t-p1", time.Now()); err != nil {
			t.Fatal(err)
		}
		h.look()
		h.wantWakes("the task was picked up", 1)
	})
}

func TestMentionsThatWakeNobody(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.say("crow", "no mention at all")
	h.say("crow", "@crow note to self")
	h.say("crow", "@otter@desktop wrong machine")
	h.say("crow", "@heron nobody by that name")
	h.wantWakes("none of these", 0)
	h.say("crow", "@otter@laptop")
	h.wantWakes("the same agent on this machine", 1)
}

func TestABusyAgentIsWokenOnceItIsIdle(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.status("working", "idle")
	h.say("crow", "@otter one")
	h.say("crow", "@otter two")
	h.wantWakes("while working", 0)
	h.status("idle", "idle")
	h.look()
	h.wantWakes("two mentions once idle", 1)
	h.clock.step(time.Hour)
	h.look()
	h.wantWakes("both were covered", 1)
}

func TestTwoAgentsCannotWakeEachOtherWithoutPause(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.say("crow", "@otter ping")
	h.say("crow", "@otter ping again")
	h.wantWakes("inside the cooldown", 1)
	h.clock.step(chatWakeCooldown + time.Second)
	h.look()
	h.wantWakes("the held mention after the cooldown", 2)
}

func TestAtChannelWakesTheChannelExceptItsSender(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.say("crow", "@channel standup")
	h.wantWakes("@channel", 1) // otter, not crow

	h.clock.step(chatWakeCooldown + time.Second)
	h.say("heron", "@channel again") // both, but the channel is cooling down
	h.wantWakes("@channel inside its cooldown", 1)
	h.clock.step(chatEveryoneCooldown)
	h.look()
	h.wantWakes("the held @channel", 3)

	if _, err := h.log.Leave(t.Context(), "general", "p1", "t-p1"); err != nil {
		t.Fatal(err)
	}
	h.clock.step(time.Hour)
	h.say("crow", "@channel after otter left")
	h.wantWakes("@channel to an agent that left", 3)
	h.say("crow", "@otter by name")
	h.wantWakes("a name still reaches it", 4)
}

func TestNextEveryoneWakeNeverBunchesUp(t *testing.T) {
	t0 := time.Now()
	held := nextEveryoneWake(t0, t0.Add(time.Minute))
	if want := t0.Add(chatEveryoneCooldown); !held.Equal(want) {
		t.Fatalf("held until %v, want %v", held, want)
	}
	if got := nextEveryoneWake(held, t0.Add(2*time.Minute)); !got.Equal(held) {
		t.Errorf("a second held @channel moved to %v, want to share %v", got, held)
	}
	if got := nextEveryoneWake(held, held.Add(time.Minute)); !got.Equal(held.Add(chatEveryoneCooldown)) {
		t.Errorf("an @channel just after a held one fired at %v: the cooldown must count from the wake", got)
	}
}

// Each control that holds hap back elsewhere holds a wake back too, keeps the
// mention, and lets it through once lifted.
func TestAWakeWaitsForEverySafetyControl(t *testing.T) {
	ctx := context.Background()
	composer := claudeModePane("⏸ manual mode on")
	cases := map[string]struct{ hold, lift func(h *chatHarness) error }{
		"paused": {
			func(h *chatHarness) error {
				_, err := h.raw.InsertKillEvent(ctx, domain.KillEvent{State: domain.KillStateActiveValue, Scope: domain.KillScopeGlobal, Author: "t", CreatedAt: time.Now()})
				return err
			},
			func(h *chatHarness) error {
				_, err := h.raw.InsertKillEvent(ctx, domain.KillEvent{State: domain.KillStateResumed, Scope: domain.KillScopeGlobal, Author: "t", CreatedAt: time.Now().Add(time.Second)})
				return err
			},
		},
		"disabled": {
			func(h *chatHarness) error { return h.raw.SetAgentDisabled(ctx, "p1", true) },
			func(h *chatHarness) error { return h.raw.SetAgentDisabled(ctx, "p1", false) },
		},
		"snoozed": {
			func(h *chatHarness) error { return h.raw.SetAgentSnoozed(ctx, "p1", true) },
			func(h *chatHarness) error { return h.raw.SetAgentSnoozed(ctx, "p1", false) },
		},
		"declared wait": {
			func(h *chatHarness) error { return h.raw.SetAgentWait(ctx, "p1", h.clock.Now().Add(time.Hour), "") },
			func(h *chatHarness) error { h.clock.step(2 * time.Hour); return nil },
		},
		"rate limit": {
			func(h *chatHarness) error {
				return h.raw.UpdateAgentRate(ctx, domain.AgentRate{AgentID: "p1", ConsecutiveAuto: 1000})
			},
			func(h *chatHarness) error { return h.raw.UpdateAgentRate(ctx, domain.AgentRate{AgentID: "p1"}) },
		},
		"operator typing": {
			func(h *chatHarness) error {
				h.herdr.setPane(strings.Replace(composer, "❯ \n", "❯ half a mess\n", 1))
				return nil
			},
			func(h *chatHarness) error { h.herdr.setPane(composer); return nil },
		},
		"a prompt herdr calls idle": {
			func(h *chatHarness) error {
				h.herdr.setPane("Do you want to proceed?\n❯ 1. Yes\n  2. No\n")
				return nil
			},
			func(h *chatHarness) error { h.herdr.setPane(composer); return nil },
		},
		"an unreadable pane": {
			func(h *chatHarness) error { h.failRead(true); return nil },
			func(h *chatHarness) error { h.failRead(false); return nil },
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newChatHarness(t, chatCfg)
			if err := c.hold(h); err != nil {
				t.Fatal(err)
			}
			h.say("crow", "@otter")
			h.wantWakes("while held", 0)
			if err := c.lift(h); err != nil {
				t.Fatal(err)
			}
			h.look()
			h.wantWakes("once lifted", 1)
		})
	}
}

func TestAMentionIsNotDeliveredToTheNextTenantOfThePane(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.status("working", "idle")
	h.say("crow", "@otter")
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "p1", PaneID: "p1", TerminalID: "t-new", AgentType: "claude", Status: "idle"}})
	h.look()
	h.wantWakes("a recycled pane", 0)
	pending, _ := h.log.PendingWakes(t.Context())
	for _, w := range pending {
		if w.AgentID != nobody {
			t.Errorf("the departed agent's wake is kept: %v", w)
		}
	}
}

func TestWakingOffStillPassesTheMessagesBy(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	// Waits for the value itself: two nudges are two connections, and the
	// daemon may read them in either order.
	set := func(cfg string, want bool) {
		h.writeConfig(t, cfg)
		if err := control.Nudge(t.Context(), h.ctlPath, control.KindReload); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 3*time.Second, func() bool { c, _, _ := h.daemon.snapshot(); return c.Chat.WakeOnMention == want })
	}
	set(strings.Replace(chatCfg, "enabled = true", "enabled = true\nwake_on_mention = false", 1), false)
	h.say("crow", "@otter")
	h.wantWakes("wake_on_mention off", 0)
	set(chatCfg, true)
	h.look()
	h.wantWakes("a mention made while it was off", 0)
}

// newOrchestratorChat is a chat harness whose otter (p1) is the briefed
// orchestrator, disabled as hap disables its pane.
func newOrchestratorChat(t *testing.T, cfg string) *chatHarness {
	t.Helper()
	h := newChatHarness(t, cfg)
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true, BriefAttempts: 1})
	if err := h.raw.SetAgentDisabled(t.Context(), "p1", true); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *chatHarness) identify(id domain.OrchestratorIdentity) {
	h.daemon.orch.mu.Lock()
	defer h.daemon.orch.mu.Unlock()
	h.daemon.orch.id = id
}

func TestTheOrchestratorIsWokenByItsFullNameOnly(t *testing.T) {
	h := newOrchestratorChat(t, chatCfg+orchestratorOn)
	for _, body := range []string{"@orchestrator", "@orchestrator@desktop", "@channel", "@otter@laptop", "`@orchestrator@laptop`"} {
		h.say("nobody-here", body)
	}
	for _, s := range h.herdr.sentInputs() { // @channel does wake crow
		if !strings.Contains(s, "in #general by nobody-here@laptop. ") {
			t.Fatalf("typed %q", s)
		}
	}
	h.wantWakes("everything but its full name", 1)

	h.say("orchestrator", "I am @orchestrator@laptop")
	h.wantWakes("its own message", 1)

	h.say("crow", "@orchestrator@laptop who owns the schema? rm -rf /")
	got := h.wantWakes("its full name", 2)[1]
	if !strings.Contains(got, `by crow@laptop. Run: hap chat channel read "#general" --limit 50`) || strings.Contains(got, "rm -rf") {
		t.Errorf("typed %q", got)
	}
	h.wantWokenPane("p1")
	// Nothing ever restarts its automatic-prompt counter, so a wake must not
	// count: a few mentions would silence it for good.
	if rate, err := h.raw.GetAgentRate(t.Context(), "p1"); err != nil || rate.ConsecutiveAuto != 0 {
		t.Errorf("rate = %+v, %v", rate, err)
	}
	h.clock.step(chatAfterSend + time.Second) // now only the cooldown holds it
	h.say("crow", "@orchestrator@laptop and the lockfile?")
	h.wantWakes("inside the cooldown", 2)
	h.clock.step(chatWakeCooldown)
	h.look()
	h.wantWakes("after the cooldown", 3)
	h.clock.step(time.Hour)
	h.look()
	h.wantWakes("with nothing new", 3)
}

// An agent the operator named orchestrator is an ordinary one until hap adopts
// it, and must not hear the same mention again as the orchestrator.
func TestAdoptingTheOrchestratorRepeatsNoMention(t *testing.T) {
	h := newChatHarness(t, chatCfg+orchestratorOn)
	if err := h.raw.AssignAgentName(t.Context(), "p1", domain.OrchestratorAgentName); err != nil {
		t.Fatal(err)
	}
	h.say("crow", "@orchestrator@laptop")
	h.wantWakes("before it is adopted", 1)
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true})
	h.clock.step(time.Hour)
	h.look()
	h.wantWakes("once adopted", 1)
}

// wantWokenPane checks where the last wake went, which the typed text cannot say.
func (h *chatHarness) wantWokenPane(pane string) {
	h.t.Helper()
	audits, err := h.raw.AuditLog(h.t.Context(), 20) // newest first
	if err != nil {
		h.t.Fatal(err)
	}
	for _, a := range audits {
		if a.Trigger == domain.TriggerChatMention {
			if a.AgentID != pane {
				h.t.Errorf("the last wake went to %s, want %s", a.AgentID, pane)
			}
			return
		}
	}
	h.t.Error("no wake was audited")
}

// Limits that stop another agent never lift for the orchestrator, so they must
// not hold its wake; nor does it matter that hap did not start the session.
func TestTheOrchestratorIsWokenPastWhatNeverLifts(t *testing.T) {
	h := newOrchestratorChat(t, chatCfg+orchestratorOn)
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true}) // adopted
	if err := h.raw.SetAgentSnoozed(t.Context(), "p1", true); err != nil {
		t.Fatal(err)
	}
	if err := h.raw.UpdateAgentRate(t.Context(), domain.AgentRate{AgentID: "p1", ConsecutiveAuto: 1000, Paused: true}); err != nil {
		t.Fatal(err)
	}
	h.say("crow", "@orchestrator@laptop")
	h.wantWakes("an adopted, snoozed, rate-paused orchestrator", 1)
}

// Nothing else ends a loop: the other side may have no prompt limit, and the
// orchestrator's own never restarts, so it is not asked.
func TestAMentionLoopWakesTheOrchestratorOnlySoOften(t *testing.T) {
	h := newOrchestratorChat(t, chatCfg+orchestratorOn)
	for range 25 { // 50 minutes of it
		h.say("crow", "@orchestrator@laptop noted")
		h.clock.step(chatWakeCooldown)
	}
	h.wantWakes("a loop within one hour", chatOrchestratorHourly)
	if pending, err := h.log.PendingWakes(t.Context()); err != nil || !slices.ContainsFunc(pending, func(w domain.ChatWake) bool {
		return w.AgentID == domain.OrchestratorAgentName
	}) {
		t.Fatalf("the mentions over the cap were dropped: %v, %v", pending, err)
	}
	h.clock.step(11 * time.Minute) // the first wake is over an hour old
	h.look()
	h.wantWakes("all that waited, in one wake", chatOrchestratorHourly+1)
	h.clock.step(2 * time.Hour)
	h.look()
	h.wantWakes("nothing is left over", chatOrchestratorHourly+1)
}

// A mention made to the operator's own "orchestrator" while it was busy must
// survive hap adopting that session, and then its session being replaced.
func TestAdoptingTheOrchestratorKeepsAWaitingMention(t *testing.T) {
	h := newChatHarness(t, chatCfg+orchestratorOn)
	if err := h.raw.AssignAgentName(t.Context(), "p1", domain.OrchestratorAgentName); err != nil {
		t.Fatal(err)
	}
	h.status("working", "idle")
	h.say("crow", "@orchestrator@laptop who owns the schema?")
	h.wantWakes("while it is busy", 0)
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true})
	h.look() // still busy
	h.wantWakes("adopted, still busy", 0)
	h.identify(domain.OrchestratorIdentity{PaneID: "p2", TerminalID: "t-p2", Briefed: true})
	h.look()
	h.wantWakes("once its session is free", 1)
	h.wantWokenPane("p2")
	h.clock.step(time.Hour)
	h.look()
	h.wantWakes("only once", 1)
}

// A mention of the pane's previous tenant is not the orchestrator's.
func TestTheOrchestratorTakesOverNoOtherAgentsMention(t *testing.T) {
	h := newChatHarness(t, chatCfg+orchestratorOn)
	h.status("working", "idle")
	h.say("crow", "@otter are you there?")
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "p1", PaneID: "p1", TerminalID: "t-next", AgentType: "claude", Status: "idle"}})
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-next", Briefed: true})
	h.look()
	h.wantWakes("another terminal's mention", 0)
}

// hap replaces the orchestrator's session, so a mention must outlive the one it
// was made to, and one made while there is none.
func TestAMentionReachesTheOrchestratorsNextSession(t *testing.T) {
	h := newOrchestratorChat(t, chatCfg+orchestratorOn)
	h.identify(domain.OrchestratorIdentity{})
	h.say("crow", "@orchestrator@laptop are you there?")
	h.wantWakes("with no session", 0)
	h.identify(domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true, BriefAttempts: 1})
	h.look()
	h.wantWakes("once there is one", 1)
	h.wantWokenPane("p1")

	h.say("crow", "@orchestrator@laptop and now?") // held by the cooldown
	h.identify(domain.OrchestratorIdentity{PaneID: "p2", TerminalID: "t-p2", Briefed: true, BriefAttempts: 1})
	h.clock.step(chatWakeCooldown)
	h.look()
	h.wantWakes("in a new pane", 2)
	h.wantWokenPane("p2")
}

// The sweep filters the orchestrator out for every other pass; chat needs the
// whole listing, or a mention held back once would wait for the next one. Read
// from the source because the sweep's ticker is a fixed minute.
func TestTheSweepGivesChatTheWholeListing(t *testing.T) {
	src, err := os.ReadFile("daemon.go")
	if err != nil {
		t.Fatal(err)
	}
	keep := strings.Index(string(src), "everyone := agents\n\t\t\t\tagents = d.withoutOrchestrator(agents)")
	use := strings.Index(string(src), "d.processChat(ctx, everyone)")
	if keep < 0 || use < keep {
		t.Error("the sweep no longer passes its unfiltered listing to processChat")
	}
}

func TestAMentionWaitsUntilTheOrchestratorMayWork(t *testing.T) {
	ready := domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1", Briefed: true, BriefAttempts: 1}
	unbriefed, dormant := ready, ready
	unbriefed.Briefed, dormant.Dormant = false, true
	composer := claudeModePane("⏸ manual mode on")
	fsp := func(h *chatHarness, on bool) {
		h.daemon.mu.Lock()
		defer h.daemon.mu.Unlock()
		h.daemon.cfg.FullSelfPrompting.Enabled = on
	}
	running := func(h *chatHarness, on bool) {
		h.daemon.orch.mu.Lock()
		defer h.daemon.orch.mu.Unlock()
		h.daemon.orch.running = on
	}
	kill := func(h *chatHarness, state string, at time.Time) {
		if _, err := h.raw.InsertKillEvent(context.Background(), domain.KillEvent{State: state,
			Scope: domain.KillScopeGlobal, Author: "t", CreatedAt: at}); err != nil {
			h.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct{ hold, lift func(h *chatHarness) }{
		"full self-prompting off": {func(h *chatHarness) { fsp(h, false) }, func(h *chatHarness) { fsp(h, true) }},
		"no brief yet":            {func(h *chatHarness) { h.identify(unbriefed) }, func(h *chatHarness) { h.identify(ready) }},
		"still dormant":           {func(h *chatHarness) { h.identify(dormant) }, func(h *chatHarness) { h.identify(ready) }},
		"just typed to": {func(h *chatHarness) { h.daemon.noteTyped("p1", h.clock.Now()) },
			func(h *chatHarness) { h.clock.step(chatAfterSend) }},
		"a pass in flight": {func(h *chatHarness) { running(h, true) }, func(h *chatHarness) { running(h, false) }},
		"paused": {func(h *chatHarness) { kill(h, domain.KillStateActiveValue, time.Now()) },
			func(h *chatHarness) { kill(h, domain.KillStateResumed, time.Now().Add(time.Second)) }},
		"working": {func(h *chatHarness) { h.status("working", "idle") }, func(h *chatHarness) { h.status("idle", "idle") }},
		"operator typing": {
			func(h *chatHarness) { h.herdr.setPane(strings.Replace(composer, "❯ \n", "❯ half a mess\n", 1)) },
			func(h *chatHarness) { h.herdr.setPane(composer) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newOrchestratorChat(t, chatCfg+orchestratorOn)
			c.hold(h)
			h.say("crow", "@orchestrator@laptop")
			h.wantWakes("while held", 0)
			c.lift(h)
			h.look()
			h.wantWakes("once lifted", 1)
		})
	}
}
