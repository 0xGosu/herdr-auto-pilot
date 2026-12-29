// Package fakeherdr fakes the Herdr surface for tests (Testing Strategy:
// integration against a faked Herdr): an events socket server speaking the
// observed herdr 0.7 protocol — one events.subscribe request per
// connection, {"event": name, "data": {...}} frames, pane.created replay on
// subscribe, per-pane pane.agent_status_changed filters — plus a fake herdr
// CLI script that records invocations and serves canned pane content.
package fakeherdr

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

type subscription struct {
	Type   string `json:"type"`
	PaneID string `json:"pane_id"`
}

type clientConn struct {
	conn net.Conn
	// id is the events.subscribe request id, which herdr echoes on an error
	// it sends mid-stream (see LoseEvents).
	id   string
	subs []subscription
}

// SocketNotification is one notification.show request the fake received.
type SocketNotification struct {
	ID       string
	Title    string
	Body     string
	Position string
	Sound    string
}

// Server is a fake Herdr events socket.
type Server struct {
	SocketPath string

	ln    net.Listener
	mu    sync.Mutex
	conns map[net.Conn]*clientConn
	panes map[string]string // paneID → workspaceID (replayed on subscribe)
	// agents is each pane's detected agent label, reported by pane.list the
	// way real herdr reports it; a pane absent here is a plain shell.
	agents map[string]string
	// statuses is each agent pane's current status, reported by pane.list.
	statuses map[string]string
	// omitAgentLabels makes pane.list carry no agent field at all, like a
	// herdr that does not report labels there (see SetPaneListLabels).
	omitAgentLabels bool
	// listPanesErr, when set, makes ListPanes fail (see SetListPanesError).
	listPanesErr error
	// noSubscribeReplay suppresses the pane.created replay on subscribe, as
	// herdr 0.9.0+ does (see SetSubscribeReplay).
	noSubscribeReplay bool
	// subscribes counts accepted events.subscribe requests per subscription
	// type (see Subscribes).
	subscribes map[string]int

	// notifications records every notification.show request; notifyShown /
	// notifyReason are the canned result, defaulting to a displayed toast.
	notifications []SocketNotification
	notifyShown   bool
	notifyReason  string
	// notifyErrCode, when set, makes notification.show answer with a
	// protocol error instead of a result.
	notifyErrCode string
	notifyErrMsg  string

	// sentTexts records every pane.send_text request, in arrival order.
	sentTexts []SocketSentText
	// sendTextOK is how many pane.send_text requests succeed before the rest
	// answer sendTextErrCode (negative = all succeed; see SetSendTextFailure).
	sendTextOK      int
	sendTextErrCode string
	sendTextErrMsg  string
	// sendTextUnknown makes pane.send_text answer the way a herdr that does not
	// know the method does (see SetSendTextUnsupported).
	sendTextUnknown bool
}

// SocketSentText is one pane.send_text request the fake received.
type SocketSentText struct {
	PaneID string
	Text   string
	At     time.Time
}

// NewServer starts a fake events socket in dir.
func NewServer(dir string) (*Server, error) {
	path := filepath.Join(dir, "herdr.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	s := &Server{
		SocketPath: path, ln: ln,
		conns:        map[net.Conn]*clientConn{},
		panes:        map[string]string{},
		agents:       map[string]string{},
		statuses:     map[string]string{},
		subscribes:   map[string]int{},
		notifyShown:  true,
		notifyReason: "shown",
		sendTextOK:   -1,
	}
	go s.accept()
	return s, nil
}

func (s *Server) accept() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serve(conn)
	}
}

func (s *Server) serve(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
			Params struct {
				Subscriptions []subscription `json:"subscriptions"`
				Title         string         `json:"title"`
				Body          string         `json:"body"`
				Position      string         `json:"position"`
				Sound         string         `json:"sound"`
				PaneID        string         `json:"pane_id"`
				Text          *string        `json:"text"`
			} `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		if req.Method == "notification.show" {
			s.mu.Lock()
			s.notifications = append(s.notifications, SocketNotification{
				ID: req.ID, Title: req.Params.Title, Body: req.Params.Body,
				Position: req.Params.Position, Sound: req.Params.Sound,
			})
			shown, reason := s.notifyShown, s.notifyReason
			errCode, errMsg := s.notifyErrCode, s.notifyErrMsg
			s.mu.Unlock()
			var resp []byte
			if errCode != "" {
				resp, _ = json.Marshal(map[string]any{
					"id": req.ID, "error": map[string]any{"code": errCode, "message": errMsg},
				})
			} else {
				resp, _ = json.Marshal(map[string]any{
					"id": req.ID, "result": map[string]any{
						"type": "notification_show", "shown": shown, "reason": reason,
					},
				})
			}
			conn.Write(append(resp, '\n'))
			continue
		}
		if req.Method == "pane.send_text" {
			conn.Write(s.answerSendText(req.ID, req.Params.PaneID, req.Params.Text))
			continue
		}
		if req.Method == "pane.list" {
			// Kept for the protocol record: hap's subscriber now takes its
			// listing from the CLI (herdr.PaneLister), so nothing in the
			// tree calls this any more. Both answers are built from
			// paneRecordsLocked, so they cannot drift apart.
			s.mu.Lock()
			var panes []map[string]any
			for _, r := range s.paneRecordsLocked() {
				p := map[string]any{"pane_id": r.PaneID, "workspace_id": r.WorkspaceID}
				if r.Agent != "" {
					p["agent"] = r.Agent
				}
				p["agent_status"] = r.AgentStatus
				panes = append(panes, p)
			}
			s.mu.Unlock()
			resp, _ := json.Marshal(map[string]any{
				"id": req.ID, "result": map[string]any{"type": "pane_list", "panes": panes},
			})
			conn.Write(append(resp, '\n'))
			continue
		}
		if req.Method != "events.subscribe" {
			continue
		}
		// Mirror real herdr: a status subscription naming a pane that no
		// longer exists is rejected with an error.
		s.mu.Lock()
		var badPane string
		for _, sub := range req.Params.Subscriptions {
			if sub.Type == "pane.agent_status_changed" && sub.PaneID != "" {
				if _, ok := s.panes[sub.PaneID]; !ok {
					badPane = sub.PaneID
					break
				}
			}
		}
		s.mu.Unlock()
		if badPane != "" {
			resp, _ := json.Marshal(map[string]any{
				"id": req.ID, "error": map[string]any{
					"code": "internal_error", "message": "failed to decode pane get error",
				},
			})
			conn.Write(append(resp, '\n'))
			continue
		}

		cc := &clientConn{conn: conn, id: req.ID, subs: req.Params.Subscriptions}
		s.mu.Lock()
		s.conns[conn] = cc
		seen := map[string]bool{}
		for _, sub := range cc.subs {
			if !seen[sub.Type] {
				seen[sub.Type] = true
				s.subscribes[sub.Type]++
			}
		}
		// herdr before 0.9.0 replays existing panes to pane.created
		// subscribers; 0.9.0+ starts with live events only.
		var replays [][]byte
		for _, sub := range cc.subs {
			if sub.Type == "pane.created" && !s.noSubscribeReplay {
				for paneID, wsID := range s.panes {
					replays = append(replays, wrap("pane_created", map[string]any{
						"type": "pane_created",
						"pane": map[string]any{"pane_id": paneID, "workspace_id": wsID},
					}))
				}
			}
		}
		s.mu.Unlock()

		ack, _ := json.Marshal(map[string]any{
			"id": req.ID, "result": map[string]any{"type": "subscription_started"},
		})
		conn.Write(append(ack, '\n'))
		for _, r := range replays {
			conn.Write(r)
		}
		// The connection is now a pure event stream (mirror real herdr).
	}
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
}

func wrap(event string, data map[string]any) []byte {
	msg, _ := json.Marshal(map[string]any{"event": event, "data": data})
	return append(msg, '\n')
}

// SetNotificationResult sets the canned notification.show result. Real herdr
// answers shown=false with a reason ("disabled", "rate_limited",
// "no_foreground_client", "busy") when it drops a toast.
func (s *Server) SetNotificationResult(shown bool, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyShown, s.notifyReason = shown, reason
	s.notifyErrCode, s.notifyErrMsg = "", ""
}

// SetNotificationError makes notification.show answer with a protocol error
// instead of a result. An empty code restores the canned result.
func (s *Server) SetNotificationError(code, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyErrCode, s.notifyErrMsg = code, message
}

// answerSendText records one pane.send_text request and renders herdr's
// answer, mirroring real herdr's shapes (verified against 0.9.0): an unknown
// method and a malformed request are both `invalid_request` with an EMPTY id
// (herdr rejects them before it has read one), a refused operation echoes the
// id with its own code.
func (s *Server) answerSendText(id, paneID string, text *string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(v map[string]any) []byte {
		b, _ := json.Marshal(v)
		return append(b, '\n')
	}
	if s.sendTextUnknown {
		return reply(map[string]any{"id": "", "error": map[string]any{
			"code": "invalid_request", "message": "invalid request: unknown variant `pane.send_text`"}})
	}
	if text == nil {
		return reply(map[string]any{"id": "", "error": map[string]any{
			"code": "invalid_request", "message": "invalid request: missing field `text`"}})
	}
	if s.sendTextOK >= 0 && len(s.sentTexts) >= s.sendTextOK {
		return reply(map[string]any{"id": id, "error": map[string]any{
			"code": s.sendTextErrCode, "message": s.sendTextErrMsg}})
	}
	s.sentTexts = append(s.sentTexts, SocketSentText{PaneID: paneID, Text: *text, At: time.Now()})
	return reply(map[string]any{"id": id, "result": map[string]any{"type": "ok"}})
}

// SocketSentTexts returns every pane.send_text request that succeeded, in
// order.
func (s *Server) SocketSentTexts() []SocketSentText {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SocketSentText(nil), s.sentTexts...)
}

// SetSendTextFailure lets the first `ok` pane.send_text requests succeed and
// answers every later one with a herdr error (code, message). A negative ok
// restores "all succeed".
func (s *Server) SetSendTextFailure(ok int, code, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendTextOK, s.sendTextErrCode, s.sendTextErrMsg = ok, code, message
}

// SetSendTextUnsupported makes pane.send_text answer as a herdr without the
// socket method does.
func (s *Server) SetSendTextUnsupported(unknown bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendTextUnknown = unknown
}

// SocketNotifications returns every notification.show request received so
// far, in order. Named apart from FakeCLI.Notifications, which records the
// `herdr notification show` COMMAND rather than the socket method.
func (s *Server) SocketNotifications() []SocketNotification {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SocketNotification(nil), s.notifications...)
}

// paneRecordsLocked renders the current pane set the way herdr's pane.list
// does. s.mu must be held.
func (s *Server) paneRecordsLocked() []domain.PaneRecord {
	records := make([]domain.PaneRecord, 0, len(s.panes))
	for paneID, wsID := range s.panes {
		r := domain.PaneRecord{PaneID: paneID, WorkspaceID: wsID, AgentStatus: "unknown"}
		if label := s.agents[paneID]; label != "" && !s.omitAgentLabels {
			r.Agent = label
		}
		if st := s.statuses[paneID]; st != "" {
			r.AgentStatus = st
		}
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].PaneID < records[j].PaneID })
	return records
}

// ListPanes satisfies herdr.PaneLister, standing in for `herdr pane list`.
// It reads the SAME state the event stream is driven from, so a test that
// adds, labels or removes a pane moves both without a second registration
// step — the property the real pair has, where the CLI is a client of the
// server it is listing.
func (s *Server) ListPanes(_ context.Context) ([]domain.PaneRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listPanesErr != nil {
		return nil, s.listPanesErr
	}
	return s.paneRecordsLocked(), nil
}

// SetListPanesError makes ListPanes fail, the way the CLI fails when herdr
// is not running (a non-zero exit carrying the error envelope).
func (s *Server) SetListPanesError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listPanesErr = err
}

// AddPane registers a pane (replayed to future pane.created subscribers and
// announced to current ones).
func (s *Server) AddPane(paneID, workspaceID string) {
	s.mu.Lock()
	s.panes[paneID] = workspaceID
	s.mu.Unlock()
	s.broadcast("pane.created", map[string]any{
		"type": "pane_created",
		"pane": map[string]any{"pane_id": paneID, "workspace_id": workspaceID},
	}, "")
}

// AddAgentPane registers a pane that already hosts a detected agent — what
// real herdr reports for a pane running claude, codex or agy: pane.list
// carries its label (any string, verbatim), so a subscriber watches its status
// from the first subscribe.
func (s *Server) AddAgentPane(paneID, workspaceID, agentLabel string) {
	s.mu.Lock()
	s.agents[paneID] = agentLabel
	s.mu.Unlock()
	s.AddPane(paneID, workspaceID)
}

// SetPaneListLabels controls whether pane.list reports agent labels (the
// default, as herdr 0.8.2 does). Off, labels still arrive through
// pane.agent_detected, the way a herdr without them in pane.list behaves.
func (s *Server) SetPaneListLabels(on bool) {
	s.mu.Lock()
	s.omitAgentLabels = !on
	s.mu.Unlock()
}

// ClearAgent drops a pane's agent label, as when the agent exits back to its
// shell: pane.list then reports the pane with no agent.
func (s *Server) ClearAgent(paneID string) {
	s.mu.Lock()
	delete(s.agents, paneID)
	s.mu.Unlock()
}

// StatusSubscriptions lists the panes live connections are subscribed to for
// pane.agent_status_changed, sorted.
func (s *Server) StatusSubscriptions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, cc := range s.conns {
		for _, sub := range cc.subs {
			if sub.Type == "pane.agent_status_changed" {
				out = append(out, sub.PaneID)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PushAgentDetected announces an agent label for a pane.
func (s *Server) PushAgentDetected(paneID, workspaceID, agentLabel string) {
	s.mu.Lock()
	if _, ok := s.panes[paneID]; !ok {
		s.panes[paneID] = workspaceID
	}
	s.agents[paneID] = agentLabel
	s.mu.Unlock()
	s.broadcast("pane.agent_detected", map[string]any{
		"type": "pane_agent_detected", "pane_id": paneID,
		"workspace_id": workspaceID, "agent": agentLabel,
	}, "")
}

// PushAgentStarted is an agent starting in a pane the way herdr 0.8.2 reports
// it: ONE state update that emits pane.agent_detected and, straight after, the
// agent's first pane.agent_status_changed — before any subscriber can react to
// the detection by subscribing the pane.
func (s *Server) PushAgentStarted(paneID, workspaceID, agentLabel, status string) {
	s.PushAgentDetected(paneID, workspaceID, agentLabel)
	s.PushTransition(paneID, workspaceID, agentLabel, status)
}

// PushTransition pushes a pane.agent_status_changed event to subscribers
// whose pane filter matches.
func (s *Server) PushTransition(paneID, workspaceID, agentLabel, status string) {
	s.mu.Lock()
	s.statuses[paneID] = status
	s.mu.Unlock()
	s.broadcast("pane.agent_status_changed", map[string]any{
		"pane_id": paneID, "workspace_id": workspaceID,
		"agent": agentLabel, "agent_status": status,
	}, paneID)
}

// broadcast delivers the event to every connection subscribed to it. For
// pane.agent_status_changed, the subscription's pane filter must match.
func (s *Server) broadcast(eventType string, data map[string]any, paneID string) {
	frame := wrap(eventType, data)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cc := range s.conns {
		for _, sub := range cc.subs {
			if sub.Type != eventType {
				continue
			}
			if eventType == "pane.agent_status_changed" && sub.PaneID != paneID {
				continue
			}
			cc.conn.Write(frame)
			break
		}
	}
}

// SetSubscribeReplay controls the pane.created replay to a new subscription.
// On (the default) mirrors herdr before 0.9.0; off mirrors 0.9.0+, where a
// subscription starts with live events only (verified live on 0.9.3) — so a
// missed detection can be recovered from pane.list alone.
func (s *Server) SetSubscribeReplay(on bool) {
	s.mu.Lock()
	s.noSubscribeReplay = !on
	s.mu.Unlock()
}

// Subscribes reports how many events.subscribe requests have named
// subscriptionType, so a test can tell that a stream resubscribed.
func (s *Server) Subscribes(subscriptionType string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.subscribes[subscriptionType]
}

// SetStatusSilently moves a pane's status WITHOUT emitting
// pane.agent_status_changed: a status change whose event a subscriber never
// read (see LoseEvents). pane.list reports the new status.
func (s *Server) SetStatusSilently(paneID, status string) {
	s.mu.Lock()
	s.statuses[paneID] = status
	s.mu.Unlock()
}

// AddAgentPaneSilently registers an agent pane WITHOUT emitting pane.created
// or pane.agent_detected: an agent start whose events a subscriber never read
// (see LoseEvents). pane.list reports it, labelled, with status.
func (s *Server) AddAgentPaneSilently(paneID, workspaceID, agentLabel, status string) {
	s.mu.Lock()
	s.panes[paneID] = workspaceID
	s.agents[paneID] = agentLabel
	s.statuses[paneID] = status
	s.mu.Unlock()
}

// LoseEvents is herdr 0.9.2+ overrunning a slow reader: every live connection
// holding a subscription of subscriptionType ("" = every connection) is sent
// an error carrying its subscription's request id and code "events_lost", then
// closed — the documented shape, never a silent skip.
func (s *Server) LoseEvents(subscriptionType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn, cc := range s.conns {
		if subscriptionType != "" && !slices.ContainsFunc(cc.subs, func(sub subscription) bool {
			return sub.Type == subscriptionType
		}) {
			continue
		}
		frame, _ := json.Marshal(map[string]any{
			"id": cc.id, "error": map[string]any{
				"code":    "events_lost",
				"message": "event subscription fell behind retained history; resubscribe and resync with session.snapshot",
			},
		})
		conn.Write(append(frame, '\n'))
		conn.Close()
		delete(s.conns, conn)
	}
}

// RemovePaneSilently drops a pane WITHOUT emitting pane.exited, simulating
// an exit event missed during a reconnect window.
func (s *Server) RemovePaneSilently(paneID string) {
	s.mu.Lock()
	delete(s.panes, paneID)
	delete(s.agents, paneID)
	delete(s.statuses, paneID)
	s.mu.Unlock()
}

// DropConnections severs all live subscriber connections (reconnect tests).
func (s *Server) DropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		conn.Close()
	}
	s.conns = map[net.Conn]*clientConn{}
}

// Close shuts the fake server down.
func (s *Server) Close() {
	s.ln.Close()
	s.DropConnections()
}

// FakeCLI is a generated shell script standing in for the herdr binary.
// Every invocation is appended to LogPath; `pane read` outputs the content
// of PaneFile; `agent list` outputs the JSON envelope real herdr prints;
// other commands succeed silently.
type FakeCLI struct {
	BinPath  string
	LogPath  string
	PaneFile string
	FailFlag string // when this file exists, every invocation fails
	// LegacyFlag: when this file exists, `agent prompt` (and `agent get` /
	// `agent start`) is rejected the way a herdr without the verb rejects it
	// (exit 2 + usage banner).
	LegacyFlag string
}

// NewFakeCLI writes the fake herdr script into dir.
func NewFakeCLI(dir string) (*FakeCLI, error) {
	f := &FakeCLI{
		BinPath:    filepath.Join(dir, "fake-herdr"),
		LogPath:    filepath.Join(dir, "herdr-calls.log"),
		PaneFile:   filepath.Join(dir, "pane-content.txt"),
		FailFlag:   filepath.Join(dir, "fail-flag"),
		LegacyFlag: filepath.Join(dir, "legacy-send-flag"),
	}
	// One log LINE per invocation: a multi-line argument (a task hand-out) is
	// escaped back to a literal \n, so Calls() stays line-addressable and a
	// paste-route send is one recorded call rather than several.
	//
	// awk, not sed: the usual `:a;N;$!ba` slurp is GNU-only for single-line
	// input, where `N` runs on the last line — GNU sed prints the pattern space,
	// BSD sed (macOS, which CI builds on) exits printing NOTHING. That would
	// silently empty the call log for every ordinary invocation.
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" | awk '{printf "%%s%%s", (NR>1 ? "\\n" : ""), $0} END{printf "\n"}' >> %q
if [ -e %q ]; then
  echo "fake herdr: induced failure" >&2
  exit 1
fi
if [ -e %q ]; then
  case "$1 $2" in
    "agent prompt"|"pane send-text"|"agent get"|"agent start")
      echo "herdr $1 commands:" >&2
      exit 2
      ;;
  esac
fi
case "$1 $2" in
  "pane read")
    cat %q 2>/dev/null
    ;;
  "pane get")
    cat %q.paneinfo 2>/dev/null
    ;;
  "agent list")
    agents_dir=%q.agents.d
    if [ -d "$agents_dir" ] && [ -n "$(ls -A "$agents_dir" 2>/dev/null)" ]; then
      first="$agents_dir/$(ls "$agents_dir" | head -n 1)"
      cat "$first"
      if [ "$(ls "$agents_dir" | wc -l)" -gt 1 ]; then rm -f "$first"; fi
    else
      cat %q.agents 2>/dev/null
    fi
    ;;
  "pane list")
    cat %q.panelist 2>/dev/null
    ;;
  "workspace list")
    cat %q.workspaces 2>/dev/null
    ;;
  "tab list")
    cat %q.tabs 2>/dev/null
    ;;
  "agent get")
    if [ -e %q.agentget ]; then
      cat %q.agentget
    else
      echo '{"error":{"code":"agent_not_found","message":"agent target not found"},"id":"cli:agent:get"}' >&2
      exit 1
    fi
    ;;
  "workspace create"|"tab create")
    if [ -e %q.createfails ]; then
      echo "fake herdr: induced create failure" >&2
      exit 1
    fi
    if [ -e %q.nopaneenv ]; then
      case " $* " in *" --env "*) echo "unknown option: --env" >&2; exit "$(cat %q.nopaneenv)" ;; esac
    fi
    cat %q.created 2>/dev/null
    ;;
  "agent start")
    if [ -e %q.startbusy ]; then
      rm -f %q.startbusy
      echo '{"error":{"code":"agent_pane_busy","message":"pane is not at a shell prompt"}}' >&2
      exit 1
    fi
    ;;
esac
exit 0
`, f.LogPath, f.FailFlag, f.LegacyFlag, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile,
		f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile, f.PaneFile)
	if err := os.WriteFile(f.BinPath, []byte(script), 0o700); err != nil {
		return nil, err
	}
	return f, nil
}

// SetAgentGet sets what `agent get` prints; with none set it answers
// agent_not_found (exit 1), as herdr does for an unknown target.
func (f *FakeCLI) SetAgentGet(content string) error {
	return os.WriteFile(f.PaneFile+".agentget", []byte(content), 0o600)
}

// SetPaneList sets what `pane list` prints.
func (f *FakeCLI) SetPaneList(content string) error {
	return os.WriteFile(f.PaneFile+".panelist", []byte(content), 0o600)
}

// SetCreated sets what `workspace create` and `tab create` print.
func (f *FakeCLI) SetCreated(content string) error {
	return os.WriteFile(f.PaneFile+".created", []byte(content), 0o600)
}

// SetStartBusyOnce makes the next `agent start` fail with agent_pane_busy, the
// refusal herdr gives while a new pane's shell is still spawning.
func (f *FakeCLI) SetStartBusyOnce() error {
	return os.WriteFile(f.PaneFile+".startbusy", nil, 0o600)
}

// SetPaneContent sets what `pane read` returns.
func (f *FakeCLI) SetPaneContent(content string) error {
	return os.WriteFile(f.PaneFile, []byte(content), 0o600)
}

// SetPaneInfo sets the raw JSON `pane get` returns.
func (f *FakeCLI) SetPaneInfo(content string) error {
	return os.WriteFile(f.PaneFile+".paneinfo", []byte(content), 0o600)
}

// SetAgentList sets the raw JSON `agent list` returns.
func (f *FakeCLI) SetAgentList(content string) error {
	return os.WriteFile(f.PaneFile+".agents", []byte(content), 0o600)
}

// SetAgentListSequence makes successive `agent list` invocations return each
// JSON in turn; the final entry repeats forever and permanently shadows
// SetAgentList for this fake. It replaces any sequence set earlier; calling
// it with no arguments removes the sequence so SetAgentList applies again.
func (f *FakeCLI) SetAgentListSequence(responses ...string) error {
	dir := f.PaneFile + ".agents.d"
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if len(responses) == 0 {
		return nil
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for i, r := range responses {
		name := filepath.Join(dir, fmt.Sprintf("%03d", i+1))
		if err := os.WriteFile(name, []byte(r), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// SetNoPaneEnv makes `workspace create` and `tab create` refuse --env, as a
// herdr that does not know the option does, with the given exit status.
func (f *FakeCLI) SetNoPaneEnv(exit int) error {
	return os.WriteFile(f.PaneFile+".nopaneenv", []byte(strconv.Itoa(exit)), 0o600)
}

// SetCreateFails makes `workspace create` and `tab create` fail (exit 1).
func (f *FakeCLI) SetCreateFails() error {
	return os.WriteFile(f.PaneFile+".createfails", nil, 0o600)
}

// SetWorkspaceList sets the raw JSON `workspace list` returns.
func (f *FakeCLI) SetWorkspaceList(content string) error {
	return os.WriteFile(f.PaneFile+".workspaces", []byte(content), 0o600)
}

// SetTabList sets the raw JSON `tab list` returns.
func (f *FakeCLI) SetTabList(content string) error {
	return os.WriteFile(f.PaneFile+".tabs", []byte(content), 0o600)
}

// SetFailing toggles induced CLI failure.
func (f *FakeCLI) SetFailing(fail bool) error {
	if fail {
		return os.WriteFile(f.FailFlag, nil, 0o600)
	}
	err := os.Remove(f.FailFlag)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Calls returns the recorded invocations, one line per call.
func (f *FakeCLI) Calls() []string {
	data, err := os.ReadFile(f.LogPath)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

// SentInputs returns the inputs delivered to an agent, in order. Every herdr
// text-submission shape counts: `pane send-text` (single-line, so a menu digit
// arrives as a keystroke), `agent prompt` (multi-line, pasted as one message),
// and the legacy `agent send` both fall back to on pre-0.7.5 herdr.
func (f *FakeCLI) SentInputs() []string {
	// In legacy mode both modern verbs are rejected, so their logged
	// invocations delivered nothing — counting them would report the
	// fallback's single delivery twice.
	verbs := []string{"pane send-text ", "agent prompt ", "agent send "}
	if _, err := os.Stat(f.LegacyFlag); err == nil {
		verbs = []string{"agent send "}
	}
	var sent []string
	for _, call := range f.Calls() {
		for _, verb := range verbs {
			rest, ok := strings.CutPrefix(call, verb)
			if !ok {
				continue
			}
			parts := strings.SplitN(rest, " ", 2)
			if len(parts) == 2 {
				sent = append(sent, parts[1])
			}
			break
		}
	}
	return sent
}

// SetLegacySend makes the fake reject both modern submission verbs (`agent
// prompt` and `pane send-text`) exactly as an older herdr does — exit status 2
// with a usage banner — so the CLI adapter's fallback to `agent send` can be
// exercised on the typed route as well as the pasted one.
func (f *FakeCLI) SetLegacySend(legacy bool) error {
	if legacy {
		return os.WriteFile(f.LegacyFlag, nil, 0o600)
	}
	err := os.Remove(f.LegacyFlag)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// Notifications returns the titles shown via `notification show`.
func (f *FakeCLI) Notifications() []string {
	var titles []string
	for _, call := range f.Calls() {
		if rest, ok := strings.CutPrefix(call, "notification show "); ok {
			if i := strings.Index(rest, " --body"); i > 0 {
				rest = rest[:i]
			}
			titles = append(titles, rest)
		}
	}
	return titles
}

// ClearLog resets the invocation log.
func (f *FakeCLI) ClearLog() {
	os.Remove(f.LogPath)
}
