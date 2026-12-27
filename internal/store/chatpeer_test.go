package store

import (
	"context"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

func TestChatPeerRowsReachOnlyTheirNode(t *testing.T) {
	a, path := openTestStore(t)
	b := openSecondNode(t, path, "bbbbbbbbbbbbbbbb")
	c := openSecondNode(t, path, "cccccccccccccccc")
	ctx, now := context.Background(), time.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(a.PutChatSignal(ctx, b.NodeID(), "one", now))
	must(a.PutChatSignal(ctx, b.NodeID(), "two", now))
	must(a.PutChatSignal(ctx, c.NodeID(), "other", now))
	if s, err := b.ChatSignals(ctx); err != nil || len(s) != 1 || s[a.NodeID()] != "two" {
		t.Errorf("b reads %v, %v; want only a's latest", s, err)
	}
	must(b.ClearChatSignals(ctx, ""))
	must(a.ClearChatSignals(ctx, c.NodeID()))
	if s, _ := c.ChatSignals(ctx); len(s) != 0 {
		t.Errorf("c still reads %v", s)
	}
	if s, _ := b.ChatSignals(ctx); len(s) != 1 {
		t.Error("clearing one node's row, or another node clearing its own, took b's")
	}

	at := time.UnixMilli(now.UnixMilli())
	for i, id := range []string{"z", "y", "x"} { // one millisecond: only seq orders them
		must(a.HoldChat(ctx, b.NodeID(), domain.ChatMessage{Seq: int64(i + 1), ID: id, Channel: "general", Agent: "crow",
			Machine: "laptop", NodeID: "claimed", SentAt: at, Body: "hi " + id}, now))
	}
	must(a.HoldChat(ctx, b.NodeID(), domain.ChatMessage{ID: "z", Channel: "general"}, now)) // again: ignored
	// A row counts only from a node of the fleet that has chat on.
	for _, chat := range []bool{false, true} {
		if got, err := b.HeldChat(ctx, 10); err != nil || len(got) != 0 {
			t.Errorf("b reads %d message(s) of a node it cannot place, %v", len(got), err)
		}
		must(a.UpsertNode(ctx, domain.NodeInfo{LastSeen: now, ChatEnabled: chat}))
	}
	got, err := b.HeldChat(ctx, 10)
	must(err)
	want := domain.ChatMessage{ID: "z", Channel: "general", Agent: "crow", Machine: "laptop", NodeID: a.NodeID(), SentAt: at, Body: "hi z"}
	if len(got) != 3 || got[0] != want || got[1].ID != "y" || got[2].ID != "x" {
		t.Fatalf("held for b: %+v", got)
	}
	if other, _ := c.HeldChat(ctx, 10); len(other) != 0 {
		t.Errorf("c reads b's messages: %v", other)
	}
	must(c.TakeHeldChat(ctx, "z"))
	must(c.DropHeldChat(ctx, b.NodeID(), "z"))
	if n, err := c.ExpireHeldChat(ctx, now.Add(time.Hour)); err != nil || n != 0 {
		t.Errorf("c expired %d of a's messages, %v", n, err)
	}
	must(b.TakeHeldChat(ctx, "z"))
	must(a.DropHeldChat(ctx, b.NodeID(), "y"))
	if n, err := a.ExpireHeldChat(ctx, now.Add(-time.Hour)); err != nil || n != 0 {
		t.Errorf("expired %d young messages, %v", n, err)
	}
	if n, err := a.ExpireHeldChat(ctx, now.Add(time.Hour)); err != nil || n != 1 {
		t.Errorf("expired %d, %v; want x alone", n, err)
	}
}

func TestPruningANodeTakesItsChatRowsBothWays(t *testing.T) {
	a, path := openTestStore(t)
	b := openSecondNode(t, path, "bbbbbbbbbbbbbbbb")
	ctx, old := context.Background(), time.Now().Add(-48*time.Hour)
	seedOfflineNode(t, b, old)
	msg := domain.ChatMessage{ID: "m", Channel: "general", Agent: "crow", SentAt: old, Body: "hi"}
	for _, err := range []error{a.PutChatSignal(ctx, b.NodeID(), "x", old), b.PutChatSignal(ctx, a.NodeID(), "x", old),
		a.HoldChat(ctx, b.NodeID(), msg, old), b.HoldChat(ctx, a.NodeID(), msg, old)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := a.PruneOfflineNode(ctx, b.NodeID(), time.Now().Add(-24*time.Hour))
	if err != nil || c.Chat != 4 {
		t.Errorf("pruned %d chat rows, %v; want 4", c.Chat, err)
	}
}

func TestANodeSaysWhetherItsOrchestratorWatches(t *testing.T) {
	a, _ := openTestStore(t)
	for _, mode := range []domain.OrchestratorMode{domain.OrchestratorWatching, domain.OrchestratorDormant} {
		if err := a.UpsertNode(t.Context(), domain.NodeInfo{LastSeen: time.Now(), Orchestrator: mode, OrchestratorPane: "p-" + string(mode)}); err != nil {
			t.Fatal(err)
		}
		if n, err := a.ListNodes(t.Context()); err != nil || n[0].Orchestrator != mode || n[0].OrchestratorPane != "p-"+string(mode) {
			t.Errorf("orchestrator %q reads back as %+v, %v", mode, n, err)
		}
	}
}

func TestANodeSaysWhetherItHasChat(t *testing.T) {
	a, _ := openTestStore(t)
	for _, on := range []bool{true, false} {
		if err := a.UpsertNode(t.Context(), domain.NodeInfo{LastSeen: time.Now(), ChatEnabled: on}); err != nil {
			t.Fatal(err)
		}
		if n, err := a.ListNodes(t.Context()); err != nil || n[0].ChatEnabled != on {
			t.Errorf("chat %v reads back as %+v, %v", on, n, err)
		}
	}
}
