// Package client implements the Caddy WS reverse tunnel agent.
package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/protocol"
	"github.com/xtaci/smux"
)

type Options struct {
	URL, Node, Key string
	// LocalPorts is a mandatory client-owned allowlist. A target is usable only
	// if its numeric ID is also authorized by the server. Server addresses are
	// deliberately NOT trusted: a compromised server cannot request arbitrary LAN targets.
	LocalPorts      map[string]string
	HTTPClient      *http.Client
	AllowInsecureWS bool // only for explicit local development
	DialTimeout     time.Duration
	Logger          *slog.Logger
}
type Client struct {
	o              Options
	mu             sync.RWMutex
	ports          map[string]string
	limit          int
	controlReady   chan struct{}
	initialBackoff time.Duration
	maxBackoff     time.Duration
	healthyWindow  time.Duration
	active         atomic.Int64
	draining       atomic.Bool
	wg             sync.WaitGroup
	online         atomic.Int64
	bytesIn        atomic.Int64
	bytesOut       atomic.Int64
	dialErrors     atomic.Int64
	dialTimeout    atomic.Int64
}

func New(o Options) (*Client, error) {
	u, err := url.Parse(o.URL)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "wss" && !(o.AllowInsecureWS && u.Scheme == "ws")) {
		return nil, errors.New("server must be a wss:// URL (ws requires explicit development opt-in)")
	}
	if o.Node == "" || o.Key == "" {
		return nil, errors.New("node and key are required")
	}
	if len(o.LocalPorts) == 0 {
		return nil, errors.New("at least one local port mapping is required")
	}
	cp := make(map[string]string, len(o.LocalPorts))
	for id, addr := range o.LocalPorts {
		n, e := strconv.ParseUint(id, 10, 16)
		if e != nil || n == 0 || strconv.FormatUint(n, 10) != id {
			return nil, fmt.Errorf("invalid port ID %q", id)
		}
		h, p, e := net.SplitHostPort(addr)
		if e != nil || h == "" {
			return nil, fmt.Errorf("invalid target for port %s", id)
		}
		pn, e := strconv.ParseUint(p, 10, 16)
		if e != nil || pn == 0 {
			return nil, fmt.Errorf("invalid target port for %s", id)
		}
		cp[id] = addr
	}
	o.LocalPorts = cp
	if o.DialTimeout == 0 {
		o.DialTimeout = 10 * time.Second
	}
	if o.DialTimeout < 0 {
		return nil, errors.New("dial timeout must be positive")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{}
	}
	// Never follow redirects with a node credential; caller transport still supports custom CA roots.
	hc := *o.HTTPClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	tr := hc.Transport
	if tr == nil {
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = def.Clone()
		}
	} else if ht, ok := tr.(*http.Transport); ok {
		tr = ht.Clone()
	}
	if ht, ok := tr.(*http.Transport); ok {
		if ht.TLSClientConfig == nil {
			ht.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		// Resumed handshakes skip VerifyPeerCertificate. Preserve the caller's opt-in.
		if ht.TLSClientConfig.ClientSessionCache == nil && ht.TLSClientConfig.VerifyPeerCertificate == nil {
			ht.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(32)
		}
		hc.Transport = ht
	}
	o.HTTPClient = &hc
	c := &Client{o: o, controlReady: make(chan struct{})}
	c.dialTimeout.Store(int64(o.DialTimeout))
	return c, nil
}
func (c *Client) apply(cfg *config) error {
	if cfg == nil || len(cfg.Ports) == 0 {
		return errors.New("server supplied no port allowlist")
	}
	p := map[string]string{}
	for id := range cfg.Ports {
		if target, ok := c.o.LocalPorts[id]; ok {
			p[id] = target
		}
	}
	if len(p) == 0 {
		return errors.New("server and local port allowlists have no overlap")
	}
	limit := cfg.MaxStreams
	if limit <= 0 {
		limit = 256
	}
	if limit > 4096 {
		return errors.New("server stream limit exceeds safety cap")
	}
	if cfg.DialTimeout != "" {
		d, err := time.ParseDuration(cfg.DialTimeout)
		if err != nil || d <= 0 || d > 5*time.Minute {
			return errors.New("invalid server dial timeout")
		}
		// Local timeout is an upper bound, never weakened by server settings.
		c.dialTimeout.Store(int64(min(d, c.o.DialTimeout)))
	}
	c.mu.Lock()
	c.ports = p
	c.limit = limit
	c.mu.Unlock()
	return nil
}
func (c *Client) connect(ctx context.Context, h hello) (*websocket.Conn, welcome, error) {
	// The bounded context is used ONLY for the handshake, never for NetConn's lifetime.
	hctx, cancel := context.WithTimeout(ctx, c.o.DialTimeout)
	defer cancel()
	conn, resp, err := websocket.Dial(hctx, c.o.URL, &websocket.DialOptions{HTTPClient: c.o.HTTPClient, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return nil, welcome{}, errors.New("WebSocket dial failed (check URL, TLS and ingress)")
	}
	conn.SetReadLimit(1 << 20)
	fail := func(err error) (*websocket.Conn, welcome, error) { conn.CloseNow(); return nil, welcome{}, err }
	if err = send(hctx, conn, "hello", h); err != nil {
		return fail(err)
	}
	e, err := receive(hctx, conn)
	if err != nil {
		return fail(err)
	}
	if e.Type != "welcome" {
		return fail(fmt.Errorf("expected welcome, got %q", e.Type))
	}
	var w welcome
	if err = json.Unmarshal(e.Payload, &w); err != nil {
		return fail(err)
	}
	return conn, w, nil
}

type worker struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (c *Client) baseBackoff() time.Duration {
	if c.initialBackoff > 0 {
		return c.initialBackoff
	}
	return time.Second
}

func (c *Client) capBackoff() time.Duration {
	if c.maxBackoff > 0 {
		return c.maxBackoff
	}
	return 15 * time.Second
}

func (c *Client) healthyAfter(interval time.Duration) time.Duration {
	if c.healthyWindow > 0 {
		return c.healthyWindow
	}
	return min(30*time.Second, max(interval, time.Second))
}

func (c *Client) controlWake() <-chan struct{} {
	c.mu.RLock()
	ch := c.controlReady
	c.mu.RUnlock()
	return ch
}

func (c *Client) notifyControlReady() {
	c.mu.Lock()
	close(c.controlReady)
	c.controlReady = make(chan struct{})
	c.mu.Unlock()
}

func pause(ctx context.Context, base time.Duration) bool {
	ok, _ := pauseOrWake(ctx, base, nil)
	return ok
}

func pauseOrWake(ctx context.Context, base time.Duration, wake <-chan struct{}) (continued, woke bool) {
	half := base / 2
	t := time.NewTimer(half + time.Duration(rand.Int64N(int64(half)+1)))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-wake:
		return true, true
	case <-t.C:
		return true, false
	}
}
func (c *Client) Run(ctx context.Context) error {
	runctx, cancel := context.WithCancel(ctx)
	workers := map[int]worker{}
	stop := func() {
		for _, w := range workers {
			w.cancel()
		}
		for _, w := range workers {
			<-w.done
		}
		clear(workers)
	}
	defer func() { cancel(); stop(); c.wg.Wait() }()
	session := ""
	backoff := c.baseBackoff()
	for runctx.Err() == nil {
		conn, w, err := c.connect(runctx, hello{Role: "control", Node: c.o.Node, Key: c.o.Key})
		if err != nil {
			c.o.Logger.Warn("control connection unavailable; retrying")
			if !pause(runctx, backoff) {
				break
			}
			backoff = min(backoff*2, c.capBackoff())
			continue
		}
		if w.Session == "" || w.Channels < 1 || w.Channels > 64 {
			conn.CloseNow()
			return errors.New("invalid server session or channel count")
		}
		if err = c.apply(w.Config); err != nil {
			conn.CloseNow()
			return err
		}
		if _, err = makeMux(w.Mux); err != nil {
			conn.CloseNow()
			return fmt.Errorf("invalid server mux config: %w", err)
		}
		hb, err := time.ParseDuration(w.Heartbeat)
		if err != nil || hb <= 0 || hb > time.Hour {
			conn.CloseNow()
			return errors.New("invalid heartbeat")
		}
		if session != w.Session {
			stop()
			session = w.Session
		}
		c.draining.Store(false)
		reconcile := func(n int) {
			for id, worker := range workers {
				if id >= n {
					worker.cancel()
					<-worker.done
					delete(workers, id)
				}
			}
			for id := 0; id < n; id++ {
				if _, ok := workers[id]; ok {
					continue
				}
				wctx, wcancel := context.WithCancel(runctx)
				done := make(chan struct{})
				workers[id] = worker{wcancel, done}
				go func(id int, s string, m *muxConfig) { defer close(done); c.dataLoop(wctx, id, s, m) }(id, session, w.Mux)
			}
		}
		reconcile(w.Channels)
		c.notifyControlReady()
		connectedAt := time.Now()
		c.o.Logger.Info("control connected", "node", c.o.Node, "channels", w.Channels)
		err = c.control(runctx, conn, hb, reconcile)
		conn.CloseNow()
		if errors.Is(err, errDrain) {
			return nil
		}
		if err != nil && runctx.Err() == nil {
			c.o.Logger.Warn("control disconnected; preserving in-flight data while reconnecting")
		}
		if time.Since(connectedAt) >= c.healthyAfter(hb) {
			backoff = c.baseBackoff()
		} else {
			backoff = min(backoff*2, c.capBackoff())
		}
		if !pause(runctx, backoff) {
			break
		}
	}
	return ctx.Err()
}

var errDrain = errors.New("server requested drain")

func (c *Client) control(ctx context.Context, conn *websocket.Conn, hb time.Duration, reconcile func(int)) error {
	ctx, cancel := context.WithCancel(ctx)
	type message struct {
		e   envelope
		err error
	}
	messages := make(chan message)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			rctx, rcancel := context.WithTimeout(ctx, hb*3)
			e, err := receive(rctx, conn)
			rcancel()
			select {
			case messages <- message{e, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() { cancel(); conn.CloseNow(); <-readerDone }()
	ticker := time.NewTicker(hb)
	defer ticker.Stop()
	var drainTimer *time.Timer
	var drainDeadline <-chan time.Time
	var drainPoll *time.Ticker
	var drainCheck <-chan time.Time
	defer func() {
		if drainTimer != nil {
			drainTimer.Stop()
		}
		if drainPoll != nil {
			drainPoll.Stop()
		}
	}()
	for {
		if c.draining.Load() && c.active.Load() == 0 {
			return errDrain
		}
		var e envelope
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-drainDeadline:
			return errDrain
		case <-drainCheck:
			continue
		case <-ticker.C:
			wctx, wcancel := context.WithTimeout(ctx, c.o.DialTimeout)
			err = send(wctx, conn, "stats", protocol.Stats{Channels: int(c.online.Load()), Streams: int(c.active.Load()), BytesIn: c.bytesIn.Load(), BytesOut: c.bytesOut.Load(), LocalDialErrors: c.dialErrors.Load()})
			wcancel()
			if err != nil {
				return err
			}
			continue
		case m := <-messages:
			e, err = m.e, m.err
			if err != nil {
				return err
			}
		}
		switch e.Type {
		case "ping":
			// Echo the original ping payload (nonce and timestamp) unchanged.
			wctx, cancel := context.WithTimeout(ctx, c.o.DialTimeout)
			err = send(wctx, conn, "pong", e.Payload)
			cancel()
			if err != nil {
				return err
			}
		case "reload_config":
			var cfg config
			if err = json.Unmarshal(e.Payload, &cfg); err != nil {
				return err
			}
			if cfg.Channels < 0 || cfg.Channels > 64 {
				return errors.New("invalid channel count")
			}
			if err = c.apply(&cfg); err != nil {
				return err
			}
			if cfg.Channels > 0 {
				reconcile(cfg.Channels)
			}
		case "drain":
			c.draining.Store(true)
			var d struct {
				Deadline string `json:"deadline"`
			}
			if err = json.Unmarshal(e.Payload, &d); err != nil {
				return err
			}
			timeout, err := time.ParseDuration(d.Deadline)
			if err != nil || timeout <= 0 {
				timeout = 30 * time.Second
			}
			timeout = min(timeout, 5*time.Minute)
			if drainTimer != nil {
				drainTimer.Stop()
			}
			if drainPoll != nil {
				drainPoll.Stop()
			}
			drainTimer = time.NewTimer(timeout)
			drainDeadline = drainTimer.C
			drainPoll = time.NewTicker(25 * time.Millisecond)
			drainCheck = drainPoll.C
		case "bye":
			return io.EOF
		case "error":
			return errors.New("server sent protocol error")
		}
	}
}
func makeMux(m *muxConfig) (*smux.Config, error) { return protocol.SmuxConfig(m) }
func (c *Client) dataLoop(ctx context.Context, id int, session string, m *muxConfig) {
	cfg, err := makeMux(m)
	if err != nil {
		c.o.Logger.Error("invalid mux config")
		return
	}
	backoff := c.baseBackoff()
	healthyThreshold := c.healthyAfter(cfg.KeepAliveInterval)
	for ctx.Err() == nil {
		wake := c.controlWake()
		connectedFor, connected, err := c.data(ctx, id, session, cfg)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.o.Logger.Warn("data channel disconnected; retrying", "channel", id)
		}
		if connected {
			// Only future control reconnects should wake a lane that was already online.
			wake = c.controlWake()
		}
		if connectedFor >= healthyThreshold {
			backoff = c.baseBackoff()
		}
		ok, woke := pauseOrWake(ctx, backoff, wake)
		if !ok {
			return
		}
		if woke {
			backoff = c.baseBackoff()
			continue
		}
		backoff = min(backoff*2, c.capBackoff())
	}
}
func (c *Client) data(ctx context.Context, id int, session string, cfg *smux.Config) (time.Duration, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, w, err := c.connect(ctx, hello{Role: "data", Node: c.o.Node, Key: c.o.Key, Session: session, ChannelID: id})
	if err != nil {
		return 0, false, err
	}
	defer conn.CloseNow()
	if w.ChannelID == nil || *w.ChannelID != id {
		return 0, false, errors.New("data channel ID mismatch")
	}
	raw := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	mux, err := smux.Client(raw, cfg)
	if err != nil {
		return 0, false, err
	}
	defer mux.Close()
	stopped := context.AfterFunc(ctx, func() { mux.Close() })
	defer stopped()
	connectedAt := time.Now()
	c.online.Add(1)
	defer c.online.Add(-1)
	c.o.Logger.Info("data channel connected", "channel", id)
	var channelActive atomic.Int64
	for {
		stream, err := mux.AcceptStream()
		if err != nil {
			return time.Since(connectedAt), true, err
		}
		c.mu.RLock()
		limit := c.limit
		c.mu.RUnlock()
		if c.draining.Load() {
			stream.Close()
			continue
		}
		if channelActive.Add(1) > int64(limit) {
			channelActive.Add(-1)
			stream.Close()
			continue
		}
		if c.active.Add(1) > 4096 {
			c.active.Add(-1)
			channelActive.Add(-1)
			stream.Close()
			continue
		}
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer c.active.Add(-1)
			defer channelActive.Add(-1)
			c.forward(ctx, stream)
		}()
	}
}
func (c *Client) forward(ctx context.Context, s *smux.Stream) {
	defer s.Close()
	s.SetReadDeadline(time.Now().Add(c.o.DialTimeout))
	br := bufio.NewReader(s)
	id, err := protocol.ReadHeader(br)
	if err != nil {
		return
	}
	s.SetReadDeadline(time.Time{})
	c.mu.RLock()
	addr, ok := c.ports[strconv.FormatUint(id, 10)]
	c.mu.RUnlock()
	if !ok {
		return
	}
	local, err := (&net.Dialer{Timeout: time.Duration(c.dialTimeout.Load())}).DialContext(ctx, "tcp", addr)
	if err != nil {
		c.dialErrors.Add(1)
		c.o.Logger.Warn("local target dial failed", "port", id)
		return
	}
	defer local.Close()
	stop := context.AfterFunc(ctx, func() { s.Close(); local.Close() })
	defer stop()
	done := make(chan struct{}, 1)
	go func() {
		n, _ := io.Copy(local, br)
		c.bytesIn.Add(n)
		if tcp, ok := local.(*net.TCPConn); ok {
			tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	n, _ := io.Copy(s, local)
	c.bytesOut.Add(n)
	// smux v1 has no stream half-close. End both directions after target EOF,
	// then join the copy goroutine to avoid leaking blocked readers.
	s.Close()
	local.Close()
	<-done
}
