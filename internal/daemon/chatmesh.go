package daemon

import (
	"context"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatmesh"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/logging"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// startChatMesh runs the exchange of chat messages with other machines, off the
// select loop. It runs under the local engine too, where it only keeps account
// of what was said while chat was local (see chatmesh).
func (d *Daemon) startChatMesh(ctx context.Context) {
	log, ok := d.opt.Chat.(ports.ChatOutbox)
	st, shared := d.opt.Store.(ports.ChatPeerStore)
	if !ok || !shared {
		return
	}
	signal := func(c chan struct{}) func() {
		return func() {
			select {
			case c <- struct{}{}: // nil under the local engine: never ready
			default:
			}
		}
	}
	mesh := chatmesh.New(chatmesh.Options{
		Self: d.opt.Store.NodeID(), Log: log, Store: st, Transport: d.opt.ChatTransport,
		Settings: d.chatSettings, Clock: d.opt.Clock,
		Arrived: func() {
			select {
			case d.nudges <- control.KindChat:
			default: // the sweep looks as well
			}
		},
		PushNow: signal(d.fleetPushNow), PullSoon: signal(d.fleetPullSoon),
	})
	d.mu.Lock()
	d.chatMesh = mesh
	d.mu.Unlock()
	d.spawn(func() {
		_ = logging.Guard("chat-mesh", func() error { mesh.Run(ctx); return nil })
	})
}

// chatSettings reads the live configuration. Whether the database is shared is
// asked of this PROCESS (FleetSync), not of the config: an engine set since the
// daemon started is not the one in use.
func (d *Daemon) chatSettings() chatmesh.Settings {
	cfg, _, _ := d.snapshot()
	s := chatmesh.Settings{
		Enabled: cfg.Chat.Enabled,
		Remote:  d.opt.FleetSync != nil && d.opt.ChatTransport != nil,
		Paused:  d.fleetSyncPaused(),
		Hold:    cfg.Chat.HoldFor(),
		Servers: ports.PeerServers{STUN: cfg.Chat.StunURLs},
	}
	if cfg.Chat.TurnReady() {
		s.Servers.TURN = cfg.Chat.TurnURL
		s.Servers.Username, s.Servers.Password = cfg.Chat.TurnUsername, cfg.Chat.TurnSecret()
	}
	return s
}

func (d *Daemon) pokeChatMesh() {
	d.mu.RLock()
	mesh := d.chatMesh
	d.mu.RUnlock()
	if mesh != nil {
		mesh.Poke()
	}
}

// chatHealth is what `hap status` says about chat; nil while it is off.
func (d *Daemon) chatHealth() *daemonhealth.ChatHealth {
	cfg, _, _ := d.snapshot()
	if d.opt.Chat == nil || !cfg.Chat.Enabled {
		return nil
	}
	h := &daemonhealth.ChatHealth{}
	switch s := d.chatSettings(); {
	case !s.Remote:
		h.Off = "the running daemon does not use a shared database; run `hap daemon --restart`"
		if err := config.ChatRemoteError(cfg); err != nil {
			h.Off = err.Error()
		}
		return h
	case s.Paused:
		h.Off = "database.sync_paused is on"
		return h
	}
	if cfg.Chat.TurnURL != "" && !cfg.Chat.TurnReady() {
		h.Note = "the relay is not used: chat.turn_url needs chat.turn_username and chat.turn_password"
	}
	d.mu.RLock()
	mesh := d.chatMesh
	d.mu.RUnlock()
	if mesh != nil {
		for _, p := range mesh.Status() {
			h.Peers = append(h.Peers, daemonhealth.ChatPeer{Machine: p.Machine, State: p.State, Via: p.Via,
				Waiting: p.Waiting, Error: p.Error})
		}
	}
	return h
}
