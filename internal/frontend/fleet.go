package frontend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// The unified view: what several machines sharing one store look like from
// any one of them.
//
// Local agents keep every map Status always had (keyed by agent id, which is a
// herdr pane id and unique on THIS machine). Remote agents arrive as fully
// resolved rows instead — pane "1" on another machine must never land in the
// same map as pane "1" here — and every remote row names its node.

// RemoteAgent is one agent on another machine, as its daemon last published it.
type RemoteAgent struct {
	domain.RosterAgent
	// Name is the short name that machine's daemon gave it ("" if none yet).
	Name string
	// NodeLabel is how that machine presents itself (hostname or its label).
	NodeLabel string
	// Stale: that machine's daemon has stopped reporting, or its roster is
	// too old to trust. Rendered, never acted on.
	Stale bool
	// LastHeard is the newest proof that machine's daemon was running
	// (domain.NodeLastHeard); zero when it never reported at all.
	LastHeard time.Time
	Disabled  bool
	// Snoozed: that machine's operator silenced notices about this agent's
	// QUEUE. Distinct from Disabled — its prompts are still answered.
	Snoozed bool
	// Wait: the agent's own declared "I am busy until then", as stored — which
	// may be LAPSED. Whether it still stands is a question about now, so the
	// renderer asks domain.AgentWait.Active rather than trusting presence.
	//
	// Compared against the READER's clock, not the owning node's. That is the
	// same approximation NodeStale and RosterFresh already make of this
	// struct's other time fields, and the consequence is bounded: a skewed
	// pair of machines renders a wait a minute early or late in a listing,
	// while every gate that ACTS on one runs on the owning daemon.
	Wait  domain.AgentWait
	Stats domain.AgentStats
}

// ShortName is the agent's own name, with no node attached, falling back to
// its id when that machine has not named it.
//
// It is what a surface uses when the node is carried by some OTHER column —
// the Agents tab renders the node label in LOCATION, so repeating it in NAME
// would spend a third of that column saying the same thing twice.
func (r RemoteAgent) ShortName() string {
	if r.Name != "" {
		return r.Name
	}
	return r.AgentID
}

// Display is the row's name as the unified surfaces print it: name@node.
//
// Kept for the surfaces where nothing else carries the node — the Escalations
// and Audit tabs' AGENT column (Status.RecordAgent) is one flat field, so the
// suffix is the only thing distinguishing two machines' pane "1".
func (r RemoteAgent) Display() string {
	return r.ShortName() + "@" + r.NodeLabel
}

// NodeLabel is the display label for a node id: its label, else the id's
// first eight characters, else the id.
func (st Status) NodeLabel(nodeID string) string {
	if nodeID == "" {
		// A legacy row predating node ids is this node's.
		nodeID = st.NodeID
	}
	if nodeID == st.NodeID && st.SelfLabel != "" {
		return st.SelfLabel
	}
	for _, n := range st.Nodes {
		if n.ID == nodeID {
			return domain.NodeLabelOrID(n)
		}
	}
	return domain.NodeLabelOrID(domain.NodeInfo{ID: nodeID})
}

// LocalOrchestrator reports whether an agent of this machine is its
// orchestrator, and what that is there to do.
//
// By the session the daemon recorded, never by name: any agent can be called
// "orchestrator", and hap answers that one like every other.
func (st Status) LocalOrchestrator(a domain.AgentTransition) (domain.OrchestratorMode, bool) {
	if !st.OrchestratorIdentity.Matches(a) {
		return domain.OrchestratorModeUnknown, false
	}
	return st.Orchestrator, true
}

// RemoteOrchestrator is LocalOrchestrator for another machine's agent, by what
// that machine published. One that never said is asked by the name and the
// disable its daemon gives the session, the only signs it leaves.
func (st Status) RemoteOrchestrator(r RemoteAgent) (domain.OrchestratorMode, bool) {
	for _, n := range st.Nodes {
		if n.ID == r.NodeID && n.Orchestrator != domain.OrchestratorModeUnknown {
			return n.Orchestrator, n.OrchestratorPane != "" && n.OrchestratorPane == r.PaneID
		}
	}
	return domain.OrchestratorModeUnknown, r.Disabled && r.Name == domain.OrchestratorAgentName
}

// RecordAgent is the AGENT column for ANY audit record — an escalation or a
// plain audit row: the local name for this node's rows, name@node for another
// machine's.
//
// It is never Status.AgentName: that map is keyed by agent id alone, and an
// agent id IS a herdr pane id, which repeats on every machine sharing the
// store. A remote row read through it either falls back to a bare pane id or,
// when the id collides with a local pane, renders a LOCAL agent's name with
// nothing marking it as another machine's. Identity is the PAIR
// (NodeID, AgentID); neither half is an address on its own.
func (st Status) RecordAgent(r domain.AuditRecord) string {
	if r.NodeID == "" || r.NodeID == st.NodeID {
		if n := st.AgentName(r.AgentID); n != "" {
			return n
		}
		return r.AgentID
	}
	name := st.FleetNames[domain.NodeAgent{NodeID: r.NodeID, AgentID: r.AgentID}]
	if name == "" {
		name = r.AgentID
	}
	return name + "@" + st.NodeLabel(r.NodeID)
}

// RemoteNodes reports how many OTHER nodes share the store and how many of
// those have stopped reporting.
func (st Status) RemoteNodes(now time.Time) (total, stale int) {
	for _, n := range st.Nodes {
		if n.ID == st.NodeID {
			continue
		}
		total++
		if domain.NodeStale(n, now) {
			stale++
		}
	}
	return total, stale
}

// fleetReads is everything fillFleet needs from the store, read by readFleet
// so GetStatus can issue it alongside its own reads.
type fleetReads struct {
	nodes     []domain.NodeInfo
	nodesErr  error
	here      int64
	hereErr   error
	names     map[domain.NodeAgent]string
	namesErr  error
	disabled  map[domain.NodeAgent]bool
	snoozed   map[domain.NodeAgent]bool
	waiting   map[domain.NodeAgent]domain.AgentWait
	stats     map[domain.NodeAgent]domain.AgentStats
	roster    []domain.RosterAgent
	published map[string]time.Time
	rosterErr error
	// paused holds each OTHER node's pause state, read per node.
	paused map[string]bool
}

// readFleet reads the other nodes' view. The node list comes first — under
// the local engine there is one node and nothing else is asked — and then
// every remaining read, the per-node pause lookups included, is issued at once.
func (a *App) readFleet(ctx context.Context, o statusOptions) fleetReads {
	var f fleetReads
	f.nodes, f.nodesErr = a.Store.ListNodes(ctx)
	if f.nodesErr != nil || len(f.nodes) < 2 {
		return f
	}
	self := a.Store.NodeID()
	reads := []func(){
		func() { f.here, f.hereErr = a.Store.CountPendingEscalationsOn(ctx, self) },
		func() { f.names, f.namesErr = a.Store.FleetAgentNames(ctx) },
		func() { f.disabled, _ = a.Store.DisabledAgentsAll(ctx) },
		func() { f.snoozed, _ = a.Store.SnoozedAgentsAll(ctx) },
		func() { f.waiting, _ = a.Store.WaitingAgentsAll(ctx) },
		func() { f.roster, f.published, f.rosterErr = a.Store.FleetRoster(ctx) },
	}
	if !o.skipStats {
		reads = append(reads, func() { f.stats, _ = a.Store.FleetAgentStats(ctx) })
	}
	pausedAt := make([]bool, len(f.nodes))
	for i, n := range f.nodes {
		if n.ID == self {
			continue
		}
		reads = append(reads, func() {
			if k, err := a.Store.LatestKillEventOn(ctx, n.ID); err == nil && domain.KillStateActive(k) {
				pausedAt[i] = true
			}
		})
	}
	Concurrently(reads...)
	f.paused = map[string]bool{}
	for i, n := range f.nodes {
		if pausedAt[i] {
			f.paused[n.ID] = true
		}
	}
	return f
}

// fillFleet adds the other nodes' view to a Status from what readFleet read.
// Best effort throughout: under the local engine there is one node and every
// fleet read is empty.
func (a *App) fillFleet(st *Status, f fleetReads) {
	st.NodeID = a.Store.NodeID()
	now := a.now()
	if f.nodesErr != nil {
		return
	}
	nodes := f.nodes
	st.Nodes = nodes
	for _, n := range nodes {
		if n.ID == st.NodeID {
			st.SelfLabel = domain.NodeLabelOrID(n)
		}
	}
	st.PendingEscalationsHere = st.PendingEscalations
	if len(nodes) < 2 {
		return
	}
	if f.hereErr == nil {
		st.PendingEscalationsHere = int(f.here)
	}
	if f.namesErr == nil {
		st.FleetNames = f.names
	}
	disabled, snoozed, stats, waiting := f.disabled, f.snoozed, f.stats, f.waiting
	if f.rosterErr != nil {
		return
	}
	roster, published := f.roster, f.published
	// Deliberately NO per-node LocationsOf lookup here. A remote agent's herdr
	// "#<workspace>-<tab>" coordinate describes a screen on a machine the
	// operator is not looking at, so no surface renders it: the Agents tab puts
	// the NODE in its LOCATION column instead, which is the thing you need in
	// order to act on the row. Building it anyway cost a store round trip per
	// remote node on every GetStatus — and the TUI refreshes every two seconds.
	for _, r := range roster {
		if r.NodeID == st.NodeID || domain.IsPlaceholderAgent(r.AgentType, r.Status) {
			continue
		}
		key := domain.NodeAgent{NodeID: r.NodeID, AgentID: r.AgentID}
		var node domain.NodeInfo
		for _, n := range nodes {
			if n.ID == r.NodeID {
				node = n
			}
		}
		st.RemoteAgents = append(st.RemoteAgents, RemoteAgent{
			RosterAgent: r,
			Name:        st.FleetNames[key],
			NodeLabel:   domain.NodeLabelOrID(node),
			Stale:       domain.NodeStale(node, now) || !domain.RosterFresh(published[r.NodeID], now),
			LastHeard:   domain.NodeLastHeard(node, published[r.NodeID]),
			Disabled:    disabled[key],
			Snoozed:     snoozed[key],
			Wait:        waiting[key],
			Stats:       stats[key],
		})
	}
	st.PausedNodes = f.paused
}

// ErrRemoteAgent reports an operation that only the agent's own machine can
// perform, asked of an agent that lives on another one.
var ErrRemoteAgent = errors.New("the agent belongs to another node")

// refuseRemoteTarget turns "no such agent here" into the useful answer when
// the name or id names an agent on ANOTHER machine: rename, enable/disable,
// mode and capture are that machine's to do. It says nothing when the target
// matches nothing anywhere (the caller's own not-found error stands).
func (a *App) refuseRemoteTarget(ctx context.Context, target, verb string) error {
	self := a.Store.NodeID()
	nodes, err := a.Store.ListNodes(ctx)
	if err != nil || len(nodes) < 2 {
		return nil
	}
	label := func(id string) string {
		for _, n := range nodes {
			if n.ID == id {
				return domain.NodeLabelOrID(n)
			}
		}
		return id
	}
	if names, err := a.Store.FleetAgentNames(ctx); err == nil {
		for k, name := range names {
			if k.NodeID != self && (name == target || k.AgentID == target) {
				return fmt.Errorf("%w: agent %q belongs to node %s — %s is local-only; run it on that machine",
					ErrRemoteAgent, target, label(k.NodeID), verb)
			}
		}
	}
	if roster, _, err := a.Store.FleetRoster(ctx); err == nil {
		for _, r := range roster {
			if r.NodeID != self && (r.AgentID == target || r.PaneID == target) {
				return fmt.Errorf("%w: agent %q belongs to node %s — %s is local-only; run it on that machine",
					ErrRemoteAgent, target, label(r.NodeID), verb)
			}
		}
	}
	return nil
}

// NodeLabelFor renders a node id for operator-facing text: its label when the
// nodes table knows it, else the id's first eight characters.
func (a *App) NodeLabelFor(ctx context.Context, nodeID string) string {
	if nodes, err := a.Store.ListNodes(ctx); err == nil {
		for _, n := range nodes {
			if n.ID == nodeID {
				return domain.NodeLabelOrID(n)
			}
		}
	}
	return domain.NodeLabelOrID(domain.NodeInfo{ID: nodeID})
}

// refuseRemoteTargetUnlessLocal is refuseRemoteTarget for verbs that resolve
// their target on the daemon (capture): a name that also exists locally is
// local and wins; only a target found on another node alone is refused.
func (a *App) refuseRemoteTargetUnlessLocal(ctx context.Context, target, verb string) error {
	if id, err := a.Store.ResolveAgent(ctx, target); err == nil && id != target {
		return nil // a local name
	}
	if roster, _, err := a.Store.LiveRoster(ctx); err == nil {
		for _, r := range roster {
			if r.AgentID == target || r.PaneID == target {
				return nil // a local id
			}
		}
	}
	return a.refuseRemoteTarget(ctx, target, verb)
}

// requireLiveDaemonFor is requireLiveDaemon for the node that owns an
// escalation: this machine's daemon when it is ours, otherwise that machine's
// heartbeat in the nodes table — a queued answer for a node whose daemon has
// stopped reporting would sit unseen.
func (a *App) requireLiveDaemonFor(ctx context.Context, nodeID string) error {
	self := a.Store.NodeID()
	if nodeID == "" || nodeID == self {
		return a.requireLiveDaemon()
	}
	nodes, err := a.Store.ListNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.ID != nodeID {
			continue
		}
		if domain.NodeStale(n, a.now()) {
			return fmt.Errorf("%w: node %s has not reported for %s; its daemon is down or unreachable, so nothing would deliver the answer",
				ErrDaemonUnavailable, domain.NodeLabelOrID(n), a.now().Sub(n.LastSeen).Round(time.Second))
		}
		return nil
	}
	return fmt.Errorf("%w: node %s is unknown to this store", ErrDaemonUnavailable, nodeID)
}

// DefaultRemoteActionTimeout bounds how long a confirm waits for ANOTHER node's daemon
// to deliver: the request travels on this node's next push and that node's
// next pull, and the verdict comes back the same way, so two sync intervals
// plus slack.
const DefaultRemoteActionTimeout = 45 * time.Second

// awaitTimeoutFor is how long to wait for a queued action's verdict.
func (a *App) awaitTimeoutFor(nodeID string) time.Duration {
	if nodeID == "" || nodeID == a.Store.NodeID() {
		return DefaultActionTimeout
	}
	if a.RemoteActionTimeout > 0 {
		return a.RemoteActionTimeout
	}
	return DefaultRemoteActionTimeout
}

// ResolveNode maps an operator's spelling of a node — its label, its id, or a
// unique prefix of the id — to the node id.
func (a *App) ResolveNode(ctx context.Context, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "self" {
		return a.Store.NodeID(), nil
	}
	nodes, err := a.Store.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	var matches []domain.NodeInfo
	for _, n := range nodes {
		if n.ID == ref || domain.NodeLabelOrID(n) == ref || n.Label == ref || strings.HasPrefix(n.ID, ref) {
			matches = append(matches, n)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].ID, nil
	case 0:
		return "", fmt.Errorf("no node matches %q (see `hap status` for the nodes sharing this store)", ref)
	default:
		var names []string
		for _, m := range matches {
			names = append(names, domain.NodeLabelOrID(m)+" ("+domain.NodeLabelOrID(domain.NodeInfo{ID: m.ID})+")")
		}
		return "", fmt.Errorf("node %q is ambiguous: %s", ref, strings.Join(names, ", "))
	}
}

// PauseNode activates the kill switch on the given node (self when empty),
// the way Pause does for this one. A remote pause takes effect when that node
// next pulls.
func (a *App) PauseNode(ctx context.Context, nodeID string) (changed bool, err error) {
	if nodeID == "" || nodeID == a.Store.NodeID() {
		return a.Pause(ctx)
	}
	latest, err := a.Store.LatestKillEventOn(ctx, nodeID)
	if err != nil {
		return false, err
	}
	if domain.KillStateActive(latest) {
		return false, nil
	}
	if _, err := a.Store.InsertKillEvent(ctx, domain.KillEvent{
		NodeID: nodeID, State: domain.KillStateActiveValue, Scope: domain.KillScopeGlobal,
		Author: a.Author, CreatedAt: time.Now(),
	}); err != nil {
		return false, err
	}
	a.emit(ctx, domain.StreamPauseOn, domain.StreamStr("scope", string(domain.KillScopeGlobal)),
		domain.StreamStr("node", nodeID))
	a.nudge(ctx, control.KindReload) // pushes sooner; the remote reads it on its pull
	return true, nil
}

// ResumeNode lifts the kill switch on the given node (self when empty).
func (a *App) ResumeNode(ctx context.Context, nodeID string) (changed bool, err error) {
	if nodeID == "" || nodeID == a.Store.NodeID() {
		return a.Resume(ctx)
	}
	latest, err := a.Store.LatestKillEventOn(ctx, nodeID)
	if err != nil {
		return false, err
	}
	if !domain.KillStateActive(latest) {
		return false, nil
	}
	if _, err := a.Store.InsertKillEvent(ctx, domain.KillEvent{
		NodeID: nodeID, State: domain.KillStateResumed, Scope: domain.KillScopeGlobal,
		Author: a.Author, CreatedAt: time.Now(),
	}); err != nil {
		return false, err
	}
	a.emit(ctx, domain.StreamPauseOff, domain.StreamStr("scope", string(domain.KillScopeGlobal)),
		domain.StreamStr("node", nodeID))
	a.nudge(ctx, control.KindReload)
	return true, nil
}
