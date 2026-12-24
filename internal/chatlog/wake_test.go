package chatlog

import (
	"context"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

func TestMembershipIsRememberedPerTerminal(t *testing.T) {
	ctx, l := context.Background(), InStateDir(t.TempDir())
	defer l.Close()
	in := func() bool {
		m, err := l.Members(ctx, "general")
		if err != nil {
			t.Fatal(err)
		}
		_, ok := m["p1"]
		return ok
	}
	join := func(terminal string, rejoin bool) {
		if err := l.Join(ctx, "general", "p1", terminal, rejoin); err != nil {
			t.Fatal(err)
		}
	}
	join("t1", false)
	if !in() {
		t.Fatal("reading a channel did not join it")
	}
	if was, err := l.Leave(ctx, "general", "p1", "t1"); err != nil || !was || in() {
		t.Fatalf("leave = %v, %v, still in = %v", was, err, in())
	}
	if join("t1", false); in() {
		t.Error("reading after leaving put the agent back")
	}
	if join("t1", true); !in() {
		t.Error("posting after leaving did not put the agent back")
	}
	_, _ = l.Leave(ctx, "general", "p1", "t1")
	if join("t2", false); !in() {
		t.Error("a new agent on a reused pane inherited the old one's leave")
	}
}

func TestAMessageIsSearchedOnceAndAWakeClaimedOnce(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	l := InStateDir(dir)
	seq, err := l.Append(ctx, domain.ChatMessage{ID: "m1", Channel: "general", SentAt: time.Now(), Body: "@p1"})
	if err != nil {
		t.Fatal(err)
	}
	w := domain.ChatWake{Seq: seq, Channel: "general", AgentID: "p1", DueAt: time.Now(), Everyone: true}
	if err := l.RecordScan(ctx, seq, []domain.ChatWake{w}); err != nil {
		t.Fatal(err)
	}
	l.Close()

	l = InStateDir(dir) // a restarted daemon
	defer l.Close()
	if msgs, err := l.Unscanned(ctx, 10); err != nil || len(msgs) != 0 {
		t.Errorf("a restart searched %d messages again (%v)", len(msgs), err)
	}
	if last, _ := l.LastChannelWake(ctx, "general"); last.IsZero() {
		t.Error("the @channel cooldown did not survive a restart")
	}
	pending, err := l.PendingWakes(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	if err := l.ClaimWakes(ctx, "p1", []int64{seq}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if pending, _ = l.PendingWakes(ctx); len(pending) != 0 {
		t.Errorf("a claimed wake is still pending: %v", pending)
	}
	if last, _ := l.LastWake(ctx, "p1"); last.IsZero() {
		t.Error("the agent's cooldown was not started")
	}
}

func TestWakesAreCountedAcrossARestart(t *testing.T) {
	ctx, dir, now := context.Background(), t.TempDir(), time.Now()
	l := InStateDir(dir)
	for _, ago := range []time.Duration{48 * time.Hour, 2 * time.Hour, 30 * time.Minute, 0} {
		if err := l.ClaimWakes(ctx, "p1", nil, now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.ClaimWakes(ctx, "p1", nil, time.Time{}); err != nil { // dropped, not made
		t.Fatal(err)
	}
	if err := l.ClaimWakes(ctx, "p2", nil, now); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l = InStateDir(dir)
	defer l.Close()
	if n, err := l.WakesSince(ctx, "p1", now.Add(-time.Hour)); err != nil || n != 2 {
		t.Errorf("%d wakes in the last hour, want 2 (%v)", n, err)
	}
	if n, err := l.WakesSince(ctx, "p1", time.UnixMilli(0)); err != nil || n != 3 {
		t.Errorf("%d wakes kept, want the 3 of the last day (%v)", n, err)
	}
}

func TestMovedWakesBelongToTheNewKeyWhateverItsTerminal(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	wake := func(seq int64, id, terminal string) domain.ChatWake {
		return domain.ChatWake{Seq: seq, Channel: "general", AgentID: id, TerminalID: terminal}
	}
	if err := l.RecordScan(ctx, 3, []domain.ChatWake{wake(1, "p1", "t1"), wake(2, "p1", "t1"), wake(2, "boss", ""), wake(3, "p1", "t0")}); err != nil {
		t.Fatal(err)
	}
	if err := l.MoveWakes(ctx, "p1", "boss", []int64{1, 2}); err != nil {
		t.Fatal(err)
	}
	pending, err := l.PendingWakes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, w := range pending {
		got[w.AgentID+"/"+w.TerminalID]++
	}
	if len(pending) != 3 || got["boss/"] != 2 || got["p1/t0"] != 1 {
		t.Errorf("wakes after the move: %v", got)
	}
}

func TestPruneTakesTheWakesOfThePrunedMessages(t *testing.T) {
	ctx, l := context.Background(), InStateDir(t.TempDir())
	defer l.Close()
	seq, _ := l.Append(ctx, domain.ChatMessage{ID: "m1", Channel: "g", SentAt: time.Now(), Body: "x"})
	if err := l.RecordScan(ctx, seq, []domain.ChatWake{{Seq: seq, Channel: "g", AgentID: "gone"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Prune(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pending, _ := l.PendingWakes(ctx); len(pending) != 0 {
		t.Errorf("a wake outlived its message: %v", pending)
	}
}

// An agent that reads faster than the daemon searches needs no wake either.
func TestAMessageReadBeforeTheSearchWakesNobody(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	one, two := post(t, l, "general", "@otter one"), post(t, l, "general", "@otter two")
	if err := l.MarkRead(ctx, "general", "p1", two, two); err != nil { // it asked for the newest one only
		t.Fatal(err)
	}
	var wakes []domain.ChatWake
	for _, agent := range []string{"p1", "p2"} {
		for _, seq := range []int64{one, two} {
			wakes = append(wakes, domain.ChatWake{Seq: seq, Channel: "general", AgentID: agent})
		}
	}
	if err := l.RecordScan(ctx, two, wakes); err != nil {
		t.Fatal(err)
	}
	got, err := l.PendingWakes(ctx)
	if err != nil || len(got) != 3 {
		t.Fatalf("pending %+v, %v; want both of p2's and p1's first", got, err)
	}
	for _, w := range got {
		if w.AgentID == "p1" && w.Seq == two {
			t.Error("the agent is woken for the message it read")
		}
	}
}

// Installing the version that introduced mentions must not wake the herd for a
// week of old ones, while the first message of a new log counts.
func TestAnUpgradedLogStartsAtItsHead(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	l := InStateDir(dir)
	post(t, l, "general", "@otter long ago")
	if msgs, err := l.Unscanned(ctx, 10); err != nil || len(msgs) != 1 {
		t.Fatalf("a new log: %d unsearched, %v; want its first message", len(msgs), err)
	}
	db, err := l.file.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE seen; DROP TABLE wakes; DROP TABLE members; DROP TABLE marks`); err != nil { // as #617 left it
		t.Fatal(err)
	}
	l.Close()
	l = InStateDir(dir)
	defer l.Close()
	post(t, l, "general", "@otter now")
	if msgs, err := l.Unscanned(ctx, 10); err != nil || len(msgs) != 1 || msgs[0].Body != "@otter now" {
		t.Errorf("after the upgrade: %q, %v; want only the new message", bodies(msgs), err)
	}
}
