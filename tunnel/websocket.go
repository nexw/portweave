package tunnel

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/protocol"
	"github.com/xtaci/smux"
)

// ServeHTTP is suitable for an exact-path Caddy route or a standard HTTP server.
// TLS is terminated by the HTTP server; the agent requires WSS by default.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	hctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	e, err := protocol.Receive(hctx, conn)
	cancel()
	if err != nil {
		return
	}
	var h protocol.Hello
	if e.Type != "hello" || json.Unmarshal(e.Payload, &h) != nil {
		conn.Close(websocket.StatusPolicyViolation, "invalid handshake")
		return
	}
	n, ok := g.get(h.Node)
	if !ok {
		conn.Close(websocket.StatusPolicyViolation, "authentication failed")
		return
	}
	n.mu.Lock()
	authorized := keyEqual(h.Key, n.cfg.Key)
	n.mu.Unlock()
	if !authorized {
		conn.Close(websocket.StatusPolicyViolation, "authentication failed")
		return
	}
	switch h.Role {
	case "control":
		g.control(r.Context(), n, conn)
	case "data":
		g.data(r.Context(), n, conn, h)
	default:
		conn.Close(websocket.StatusPolicyViolation, "invalid role")
	}
}
func (g *Gateway) control(ctx context.Context, n *node, conn *websocket.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n.mu.Lock()
	if n.session == "" {
		s, err := newSession()
		if err != nil {
			n.mu.Unlock()
			return
		}
		n.session = s
	}
	previous := n.control
	n.control = conn
	n.draining = false
	if n.grace != nil {
		n.grace.Stop()
		n.grace = nil
	}
	cfg, session := n.cfg, n.session
	n.notify()
	n.mu.Unlock()
	if previous != nil {
		previous.CloseNow()
	}
	defer func() {
		n.mu.Lock()
		if n.control != conn || n.session != session {
			n.mu.Unlock()
			return
		}
		n.control = nil
		n.notify()
		// Generation checks protect a newly reconnected control/session from an
		// old timer, even if Stop races with a timer already executing.
		n.grace = time.AfterFunc(cfg.Heartbeat*3, func() {
			n.mu.Lock()
			if n.control != nil || n.session != session {
				n.mu.Unlock()
				return
			}
			lanes := n.lanes
			n.lanes = map[int]*lane{}
			n.session = ""
			n.notify()
			n.mu.Unlock()
			for _, l := range lanes {
				l.mux.Close()
			}
		})
		n.mu.Unlock()
	}()
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	err := protocol.Send(wctx, conn, "welcome", protocol.Welcome{Session: session, Heartbeat: cfg.Heartbeat.String(), Channels: cfg.Channels, Config: wireConfig(cfg), Mux: &protocol.Mux{Version: 1, Interval: "10s", Timeout: "30s"}})
	wcancel()
	if err != nil {
		return
	}
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		tick := time.NewTicker(cfg.Heartbeat)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pctx, pcancel := context.WithTimeout(ctx, cfg.Heartbeat)
				err := protocol.Send(pctx, conn, "ping", protocol.Ping{Ts: time.Now().UnixNano()})
				pcancel()
				if err != nil {
					conn.CloseNow()
					return
				}
			}
		}
	}()
	defer func() { cancel(); conn.CloseNow(); <-pingDone }()
	for {
		// A timeout ends this connection. Never retry Read on a context-expired WS.
		rctx, rcancel := context.WithTimeout(ctx, cfg.Heartbeat*3)
		e, err := protocol.Receive(rctx, conn)
		rcancel()
		if err != nil {
			return
		}
		switch e.Type {
		case "ping":
			pctx, pcancel := context.WithTimeout(ctx, cfg.Heartbeat)
			err = protocol.Send(pctx, conn, "pong", e.Payload)
			pcancel()
			if err != nil {
				return
			}
		case "stats":
			var s protocol.Stats
			if json.Unmarshal(e.Payload, &s) == nil {
				n.mu.Lock()
				if n.control == conn {
					n.stats = s
				}
				n.mu.Unlock()
			}
		case "bye":
			return
		}
	}
}
func (g *Gateway) data(ctx context.Context, n *node, conn *websocket.Conn, h protocol.Hello) {
	n.mu.Lock()
	valid := n.control != nil && !n.draining && h.Session != "" && h.Session == n.session && h.ChannelID >= 0 && h.ChannelID < n.cfg.Channels
	n.mu.Unlock()
	if !valid {
		conn.Close(websocket.StatusPolicyViolation, "invalid data binding")
		return
	}
	cid := h.ChannelID
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := protocol.Send(wctx, conn, "welcome", protocol.Welcome{ChannelID: &cid})
	cancel()
	if err != nil {
		return
	}
	muxCfg, _ := protocol.SmuxConfig(nil)
	mux, err := smux.Server(websocket.NetConn(ctx, conn, websocket.MessageBinary), muxCfg)
	if err != nil {
		return
	}
	defer mux.Close()
	l := &lane{id: cid, mux: mux}
	n.mu.Lock()
	// A control may have disconnected or expired while the data welcome was sent.
	if n.control == nil || n.draining || n.session != h.Session || cid >= n.cfg.Channels {
		n.mu.Unlock()
		return
	}
	old := n.lanes[cid]
	n.lanes[cid] = l
	n.notify()
	n.mu.Unlock()
	if old != nil {
		old.mux.Close()
	}
	defer func() {
		n.mu.Lock()
		if n.lanes[cid] == l {
			delete(n.lanes, cid)
			n.notify()
		}
		n.mu.Unlock()
	}()
	// Agent-originated application streams are forbidden. AcceptStream also
	// provides a blocking lifetime wait without polling or detached goroutines.
	for {
		s, err := mux.AcceptStream()
		if err != nil {
			return
		}
		s.Close()
	}
}
