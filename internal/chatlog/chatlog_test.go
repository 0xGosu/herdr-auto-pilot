package chatlog

import (
	"context"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

var _ ports.ChatLog = (*Log)(nil)

func post(t *testing.T, l *Log, channel, body string) int64 {
	t.Helper()
	seq, err := l.Append(context.Background(), domain.ChatMessage{
		ID: NewID(), Channel: channel, Agent: "otter", Machine: "laptop", NodeID: "n", SentAt: time.Now(), Body: body})
	if err != nil || seq == 0 {
		t.Fatalf("append: seq %d, %v", seq, err)
	}
	return seq
}

func bodies(msgs []domain.ChatMessage) (out string) {
	for _, m := range msgs {
		out += m.Body
	}
	return out
}

func TestReadsAreOldestFirstAndPerChannel(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	first := post(t, l, "general", "a")
	post(t, l, "ops", "x")
	post(t, l, "general", "b")
	post(t, l, "general", "c")

	if got, err := l.Latest(ctx, "general", 2); err != nil || bodies(got) != "bc" {
		t.Errorf("Latest = %q, %v; want the newest two, oldest first", bodies(got), err)
	}
	if got, err := l.Since(ctx, "general", first, 10); err != nil || bodies(got) != "bc" {
		t.Errorf("Since = %q, %v", bodies(got), err)
	}
	if n, err := l.Counts(ctx); err != nil || n["general"] != 3 || n["ops"] != 1 {
		t.Errorf("Counts = %v, %v", n, err)
	}
}

func TestPagesCountBackFromTheNewest(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	expired := post(t, l, "general", "z")
	for _, b := range []string{"a", "b", "c", "d", "e"} {
		post(t, l, "general", b)
		post(t, l, "ops", "x")
	}
	// Past retention, and not pruned: no daemon runs here.
	db, err := l.file.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET stored_at = ? WHERE seq = ?`,
		time.Now().Add(-Retention-time.Minute).UnixMilli(), expired); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		offset, limit int
		want          string
	}{{0, 2, "de"}, {2, 2, "bc"}, {4, 2, "a"}, {5, 2, ""}, {0, 99, "abcde"}} {
		got, total, err := l.Page(ctx, "general", tc.offset, tc.limit)
		if err != nil || bodies(got) != tc.want || total != 5 {
			t.Errorf("Page(%d, %d) = %q of %d, %v; want %q of 5", tc.offset, tc.limit, bodies(got), total, err, tc.want)
		}
	}
}

func TestASecondCopyIsDropped(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	m := domain.ChatMessage{ID: "one", Channel: "general", SentAt: time.Now(), Body: "a"}
	if seq, err := l.Append(ctx, m); err != nil || seq == 0 {
		t.Fatalf("first append: %d, %v", seq, err)
	}
	if seq, err := l.Append(ctx, m); err != nil || seq != 0 {
		t.Errorf("second append = %d, %v; want 0", seq, err)
	}
	if got, _ := l.Latest(ctx, "general", 10); len(got) != 1 {
		t.Errorf("the log holds %d copies", len(got))
	}
}

// Retention counts from when THIS machine stored the message. The sender's
// timestamp is another clock's, and a late arrival would be pruned unread.
func TestPruneGoesByArrivalAndKeepsTheHead(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	if _, err := l.Append(ctx, domain.ChatMessage{ID: "late", Channel: "general",
		SentAt: time.Now().Add(-30 * 24 * time.Hour), Body: "a"}); err != nil {
		t.Fatal(err)
	}
	if n, err := l.Prune(ctx, time.Now().Add(-Retention)); err != nil || n != 0 {
		t.Fatalf("pruned %d just-arrived message(s), %v", n, err)
	}
	if n, err := l.Prune(ctx, time.Now().Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	if head, err := l.Head(ctx); err != nil || head != 1 {
		t.Errorf("head = %d, %v after a prune; a resuming reader compares against it", head, err)
	}
}

// The bound that holds with no daemon to prune: a looping agent cannot fill the
// disk, and a busy channel does not push out a quiet one.
func TestAChannelKeepsOnlyItsNewestMessages(t *testing.T) {
	ctx := context.Background()
	l := InStateDir(t.TempDir())
	defer l.Close()
	l.maxPerChannel = 3
	post(t, l, "quiet", "q")
	for _, b := range []string{"a", "b", "c", "d", "e"} {
		post(t, l, "busy", b)
	}
	if n, err := l.Counts(ctx); err != nil || n["busy"] != 3 || n["quiet"] != 1 {
		t.Errorf("Counts = %v, %v", n, err)
	}
	if got, _ := l.Latest(ctx, "busy", 10); len(got) != 3 || got[0].Body != "c" {
		t.Errorf("kept %q, want the newest three", bodies(got))
	}
}
