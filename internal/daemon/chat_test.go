package daemon

import (
	"context"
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
	if !strings.Contains(got, `You were mentioned in #general by crow@laptop. Run: hap chat channel read "#general"`) ||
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

func TestTheOrchestratorIsNeverWoken(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	h.stop()
	h.daemon.opt.StateDir = t.TempDir()
	a := domain.AgentTransition{AgentID: "p1", PaneID: "p1", TerminalID: "t-p1", AgentType: "claude", Status: "idle"}
	if why := h.daemon.chatWakeHeld(t.Context(), a, time.Now()); why != "" {
		t.Fatalf("control: an ordinary agent is held: %s", why)
	}
	h.daemon.orch.mu.Lock()
	h.daemon.orch.id = domain.OrchestratorIdentity{PaneID: "p1", TerminalID: "t-p1"}
	h.daemon.orch.mu.Unlock()
	if h.daemon.chatWakeHeld(t.Context(), a, time.Now()) == "" {
		t.Error("the orchestrator may be woken by a mention")
	}
}
