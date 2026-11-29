package client

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"
)

type fixture struct {
	mu       sync.Mutex
	control  *websocket.Conn
	data     *smux.Session
	controls int
	sessions int
	server   *httptest.Server
}

func (f *fixture) snapshot() (*websocket.Conn, *smux.Session, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.control, f.data, f.controls, f.sessions
}
func eventually(t *testing.T, p func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if p() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition timed out")
}
func startFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{}
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		e, err := receive(ctx, conn)
		if err != nil {
			return
		}
		var h hello
		if json.Unmarshal(e.Payload, &h) != nil || h.Key != "secret" || h.Node != "home" {
			return
		}
		if h.Role == "control" {
			f.mu.Lock()
			f.control = conn
			f.controls++
			f.mu.Unlock()
			if send(ctx, conn, "welcome", welcome{Session: "stable-session", Channels: 1, Heartbeat: "1s", Config: &config{Ports: map[string]string{"8080": "192.0.2.1:1"}, MaxStreams: 64}}) != nil {
				return
			}
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			// Check pong shape as well as liveness.
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
				if send(ctx, conn, "ping", map[string]any{"nonce": "test-nonce", "ts": 123}) != nil {
					return
				}
				e, err := receive(ctx, conn)
				for err == nil && e.Type == "stats" {
					e, err = receive(ctx, conn)
				}
				if err != nil {
					return
				}
				var p struct {
					Nonce string `json:"nonce"`
					Ts    int    `json:"ts"`
				}
				if json.Unmarshal(e.Payload, &p) != nil || e.Type != "pong" || p.Nonce != "test-nonce" || p.Ts != 123 {
					return
				}
			}
		}
		if h.Session != "stable-session" {
			return
		}
		id := h.ChannelID
		if send(ctx, conn, "welcome", welcome{ChannelID: &id}) != nil {
			return
		}
		cfg, _ := makeMux(nil)
		sess, err := smux.Server(websocket.NetConn(ctx, conn, websocket.MessageBinary), cfg)
		if err != nil {
			return
		}
		defer sess.Close()
		f.mu.Lock()
		f.data = sess
		f.sessions++
		f.mu.Unlock()
		<-sess.CloseChan()
	}))
	t.Cleanup(f.server.Close)
	return f
}
func startClient(t *testing.T, f *fixture, target string) (*Client, func()) {
	t.Helper()
	c, err := New(Options{URL: "wss" + strings.TrimPrefix(f.server.URL, "https") + "/ws", Node: "home", Key: "secret", LocalPorts: map[string]string{"8080": target}, HTTPClient: f.server.Client(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("client shutdown hung")
		}
	}
	t.Cleanup(stop)
	eventually(t, func() bool { _, s, _, _ := f.snapshot(); return s != nil })
	return c, stop
}
func request(t *testing.T, sess *smux.Session, id uint64, body string) string {
	t.Helper()
	s, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.SetDeadline(time.Now().Add(5 * time.Second))
	hdr := []byte{1}
	hdr = binary.AppendUvarint(hdr, id)
	req := "POST / HTTP/1.1\r\nHost: local\r\nConnection: close\r\nContent-Length: " + strconvI(len(body)) + "\r\n\r\n" + body
	// Header and HTTP bytes in one write exercise buffered-header preservation.
	if _, err = s.Write(append(hdr, []byte(req)...)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(s), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func strconvI(n int) string { return fmt.Sprintf("%d", n) }
func TestTLSForwardConcurrentReconnectAndDrain(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))
	defer backend.Close()
	f := startFixture(t)
	c, _ := startClient(t, f, strings.TrimPrefix(backend.URL, "http://"))
	_, sess, _, _ := f.snapshot()
	// Large payload spans many WS and smux frames; target from server is deliberately unreachable.
	payload := strings.Repeat("abc123", 40000)
	if got := request(t, sess, 8080, payload); got != payload {
		t.Fatal("payload mismatch")
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := request(t, sess, 8080, "concurrent"); got != "concurrent" {
				t.Error("bad response")
			}
		}()
	}
	wg.Wait()
	// A lost control connection must preserve the old data session.
	ctrl, old, controls, _ := f.snapshot()
	ctrl.CloseNow()
	eventually(t, func() bool { _, _, n, _ := f.snapshot(); return n > controls })
	_, current, _, _ := f.snapshot()
	if old != current {
		t.Fatal("control reconnect replaced healthy data channel")
	}
	if got := request(t, current, 8080, "after reconnect"); got != "after reconnect" {
		t.Fatal(got)
	}
	_, _, _, before := f.snapshot()
	current.Close()
	eventually(t, func() bool { _, _, _, n := f.snapshot(); return n > before })
	ctrl, _, _, _ = f.snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := send(ctx, ctrl, "reload_config", config{Ports: map[string]string{"8080": "203.0.113.1:2"}, MaxStreams: 64}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return c.ports["8080"] == strings.TrimPrefix(backend.URL, "http://")
	})
	if err := send(ctx, ctrl, "drain", map[string]string{"deadline": "100ms"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return c.draining.Load() })
}
func TestValidationAndAllowlist(t *testing.T) {
	base := Options{URL: "wss://example.com/ws", Node: "n", Key: "k", LocalPorts: map[string]string{"8080": "127.0.0.1:8080"}}
	c, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.apply(&config{Ports: map[string]string{"22": "127.0.0.1:22"}}); err == nil {
		t.Fatal("accepted unauthorized mapping")
	}
	base.URL = "ws://example.com/ws"
	if _, err = New(base); err == nil {
		t.Fatal("plaintext accepted")
	}
	base.URL = "wss://example.com/ws"
	base.LocalPorts = map[string]string{"080": "127.0.0.1:8080"}
	if _, err = New(base); err == nil {
		t.Fatal("noncanonical port accepted")
	}
}
func TestBadHeaderAndUnknownPort(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unauthorized request reached backend") }))
	defer backend.Close()
	f := startFixture(t)
	_, _ = startClient(t, f, strings.TrimPrefix(backend.URL, "http://"))
	_, sess, _, _ := f.snapshot()
	for _, header := range [][]byte{{2, 1}, {1, 22}} {
		s, err := sess.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		s.SetDeadline(time.Now().Add(time.Second))
		s.Write(header)
		b := make([]byte, 1)
		if _, err = s.Read(b); err == nil {
			t.Fatal("invalid stream remained open")
		}
		s.Close()
	}
}
