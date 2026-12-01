// Package tunnel implements the reverse-tunnel server independently of Caddy.
package tunnel

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/protocol"
	"github.com/xtaci/smux"
)

var (
	ErrUnavailable = errors.New("tunnel node unavailable")
	ErrQueueFull   = errors.New("tunnel capacity wait timed out")
	ErrPort        = errors.New("tunnel port is not authorized")
)

// NodeConfig uses port IDs as routing capabilities, not public listening ports.
// Addresses are provided for compatibility with other agents; the Portweave
// agent additionally requires client-owned target mappings.
type NodeConfig struct {
	Key          string            `json:"key"`
	Ports        map[string]string `json:"ports"`
	Channels     int               `json:"channels,omitempty"`
	MaxStreams   int               `json:"max_streams_per_conn,omitempty"`
	Heartbeat    time.Duration     `json:"-"`
	QueueTimeout time.Duration     `json:"-"`
	DialTimeout  time.Duration     `json:"-"`
}

func normalize(c NodeConfig) (NodeConfig, error) {
	if c.Key == "" {
		return c, errors.New("node key is required")
	}
	if c.Channels == 0 {
		c.Channels = 4
	}
	if c.MaxStreams == 0 {
		c.MaxStreams = 256
	}
	if c.Heartbeat == 0 {
		c.Heartbeat = 15 * time.Second
	}
	if c.QueueTimeout == 0 {
		c.QueueTimeout = 5 * time.Second
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = 10 * time.Second
	}
	if c.Channels < 1 || c.Channels > 64 || c.MaxStreams < 1 || c.MaxStreams > 4096 {
		return c, errors.New("invalid node capacity")
	}
	if c.Heartbeat < 100*time.Millisecond || c.Heartbeat > time.Hour || c.QueueTimeout < 0 || c.DialTimeout < 0 {
		return c, errors.New("invalid node timeout")
	}
	if len(c.Ports) == 0 {
		return c, errors.New("at least one node port is required")
	}
	ports := make(map[string]string, len(c.Ports))
	for id, addr := range c.Ports {
		n, e := strconv.ParseUint(id, 10, 16)
		if e != nil || n == 0 || strconv.FormatUint(n, 10) != id {
			return c, fmt.Errorf("invalid port ID %q", id)
		}
		host, p, e := net.SplitHostPort(addr)
		if e != nil || host == "" {
			return c, fmt.Errorf("invalid address for port %s", id)
		}
		pn, e := strconv.ParseUint(p, 10, 16)
		if e != nil || pn == 0 {
			return c, fmt.Errorf("invalid target port for %s", id)
		}
		ports[id] = addr
	}
	c.Ports = ports
	return c, nil
}
func wireConfig(c NodeConfig) *protocol.Config {
	return &protocol.Config{Ports: c.Ports, Channels: c.Channels, MaxStreams: c.MaxStreams, DialTimeout: c.DialTimeout.String()}
}

type lane struct {
	id     int
	mux    *smux.Session
	active int
}
type node struct {
	mu       sync.Mutex
	cfg      NodeConfig
	control  *websocket.Conn
	session  string
	lanes    map[int]*lane
	changed  chan struct{}
	grace    *time.Timer
	draining bool
	stats    protocol.Stats
}

func (n *node) notify() { close(n.changed); n.changed = make(chan struct{}) }

type Gateway struct {
	mu     sync.RWMutex
	nodes  map[string]*node
	closed bool
}

func New() *Gateway { return &Gateway{nodes: make(map[string]*node)} }
func (g *Gateway) Register(name string, cfg NodeConfig) error {
	if name == "" {
		return errors.New("node name is required")
	}
	c, err := normalize(cfg)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return errors.New("gateway closed")
	}
	if _, exists := g.nodes[name]; exists {
		return fmt.Errorf("duplicate node %q", name)
	}
	g.nodes[name] = &node{cfg: c, lanes: map[int]*lane{}, changed: make(chan struct{})}
	return nil
}
func (g *Gateway) get(name string) (*node, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.closed {
		return nil, false
	}
	n, ok := g.nodes[name]
	return n, ok
}
func (g *Gateway) Close() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	ns := make([]*node, 0, len(g.nodes))
	for _, n := range g.nodes {
		ns = append(ns, n)
	}
	g.mu.Unlock()
	for _, n := range ns {
		n.mu.Lock()
		if n.grace != nil {
			n.grace.Stop()
		}
		ctrl := n.control
		n.control = nil
		n.session = ""
		lanes := n.lanes
		n.lanes = map[int]*lane{}
		n.notify()
		n.mu.Unlock()
		if ctrl != nil {
			ctrl.CloseNow()
		}
		for _, l := range lanes {
			l.mux.Close()
		}
	}
	return nil
}
func keyEqual(a, b string) bool {
	ah, bh := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ah[:], bh[:]) == 1
}
func newSession() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Open reserves one stream using least-active selection, waiting for capacity
// without polling. Its reservation is returned exactly once when Close is called.
// If opening the stream or writing the stream header fails due to a broken lane
// before any application bytes are sent, the unhealthy lane is evicted and Open
// retries on another healthy lane within the same dial deadline.
func (g *Gateway) Open(ctx context.Context, name string, port uint64) (net.Conn, error) {
	n, ok := g.get(name)
	if !ok {
		return nil, ErrUnavailable
	}
	n.mu.Lock()
	cfg := n.cfg
	n.mu.Unlock()
	qctx, cancel := context.WithTimeout(ctx, cfg.QueueTimeout)
	defer cancel()
	selected, err := reserveLane(ctx, qctx, n, port, true, nil)
	if err != nil {
		return nil, err
	}
	dctx, dcancel := context.WithTimeout(ctx, cfg.DialTimeout)
	defer dcancel()
	var tried map[*lane]struct{}
	for {
		c, err := openOnLane(dctx, n, selected, port)
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil || dctx.Err() != nil {
			return nil, err
		}
		// Zero application bytes have been sent; evict the broken lane and fail
		// over to another healthy lane if one is immediately available.
		n.mu.Lock()
		if n.lanes[selected.id] == selected {
			delete(n.lanes, selected.id)
			n.notify()
		}
		n.mu.Unlock()
		selected.mux.Close()
		if tried == nil {
			tried = make(map[*lane]struct{}, 2)
		}
		tried[selected] = struct{}{}
		next, rerr := reserveLane(ctx, qctx, n, port, false, tried)
		if rerr != nil {
			return nil, err
		}
		selected = next
	}
}

func reserveLane(ctx, qctx context.Context, n *node, port uint64, wait bool, exclude map[*lane]struct{}) (*lane, error) {
	portKey := strconv.FormatUint(port, 10)
	for {
		n.mu.Lock()
		if n.control == nil || n.draining {
			n.mu.Unlock()
			return nil, ErrUnavailable
		}
		if _, ok := n.cfg.Ports[portKey]; !ok {
			n.mu.Unlock()
			return nil, ErrPort
		}
		var selected *lane
		for _, l := range n.lanes {
			if _, skip := exclude[l]; skip {
				continue
			}
			if !l.mux.IsClosed() && l.active < n.cfg.MaxStreams && (selected == nil || l.active < selected.active) {
				selected = l
			}
		}
		if selected != nil {
			selected.active++
			n.mu.Unlock()
			return selected, nil
		}
		if !wait {
			n.mu.Unlock()
			return nil, ErrQueueFull
		}
		changed := n.changed
		n.mu.Unlock()
		select {
		case <-changed:
		case <-qctx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrQueueFull
		}
	}
}

func openOnLane(dctx context.Context, n *node, l *lane, port uint64) (net.Conn, error) {
	release := func() { n.mu.Lock(); l.active--; n.notify(); n.mu.Unlock() }
	type result struct {
		s   *smux.Stream
		err error
	}
	ready := make(chan result)
	// smux has no context-aware OpenStream. If the caller leaves, a late result
	// is closed by its owner; no abandoned stream or reservation is retained.
	go func() {
		s, err := l.mux.OpenStream()
		select {
		case ready <- result{s, err}:
		case <-dctx.Done():
			if s != nil {
				s.Close()
			}
			release()
		}
	}()
	select {
	case <-dctx.Done():
		return nil, dctx.Err()
	case r := <-ready:
		if r.err != nil {
			release()
			return nil, r.err
		}
		c := &streamConn{Conn: r.s, release: release}
		stop := context.AfterFunc(dctx, func() { c.Close() })
		if dl, ok := dctx.Deadline(); ok {
			r.s.SetWriteDeadline(dl)
		}
		err := protocol.WriteHeader(r.s, port)
		r.s.SetWriteDeadline(time.Time{})
		if !stop() || err != nil {
			c.Close()
			if err == nil {
				err = dctx.Err()
			}
			return nil, err
		}
		return c, nil
	}
}

type streamConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *streamConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }

// Reconfigure changes routing authorization and capacity without reconnecting.
// Key and heartbeat changes require a full restart and are rejected here.
func (g *Gateway) Reconfigure(ctx context.Context, name string, cfg NodeConfig) error {
	n, ok := g.get(name)
	if !ok {
		return ErrUnavailable
	}
	cfg, err := normalize(cfg)
	if err != nil {
		return err
	}
	n.mu.Lock()
	if cfg.Key != n.cfg.Key || cfg.Heartbeat != n.cfg.Heartbeat {
		n.mu.Unlock()
		return errors.New("key/heartbeat change requires restart")
	}
	n.cfg = cfg
	ctrl := n.control
	var removed []*lane
	for id, l := range n.lanes {
		if id >= cfg.Channels {
			removed = append(removed, l)
			delete(n.lanes, id)
		}
	}
	n.notify()
	n.mu.Unlock()
	for _, l := range removed {
		l.mux.Close()
	}
	if ctrl == nil {
		return nil
	}
	return protocol.Send(ctx, ctrl, "reload_config", wireConfig(cfg))
}
func (g *Gateway) Drain(ctx context.Context, name string, deadline time.Duration) error {
	n, ok := g.get(name)
	if !ok {
		return ErrUnavailable
	}
	if deadline <= 0 || deadline > 5*time.Minute {
		return errors.New("invalid drain deadline")
	}
	n.mu.Lock()
	n.draining = true
	ctrl := n.control
	n.notify()
	n.mu.Unlock()
	if ctrl == nil {
		return ErrUnavailable
	}
	return protocol.Send(ctx, ctrl, "drain", protocol.Drain{Deadline: deadline.String()})
}

type Status struct {
	Node               string         `json:"node"`
	Connected          bool           `json:"connected"`
	Channels           int            `json:"channels"`
	ConfiguredChannels int            `json:"configured_channels"`
	ActiveStreams      int            `json:"active_streams"`
	Draining           bool           `json:"draining"`
	Agent              protocol.Stats `json:"agent"`
}

func (g *Gateway) Status() []Status {
	g.mu.RLock()
	defer g.mu.RUnlock()
	result := make([]Status, 0, len(g.nodes))
	for name, n := range g.nodes {
		n.mu.Lock()
		s := Status{Node: name, Connected: n.control != nil, ConfiguredChannels: n.cfg.Channels, Draining: n.draining, Agent: n.stats}
		for _, l := range n.lanes {
			if !l.mux.IsClosed() {
				s.Channels++
			}
			s.ActiveStreams += l.active
		}
		n.mu.Unlock()
		result = append(result, s)
	}
	return result
}
