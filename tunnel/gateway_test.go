package tunnel_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/client"
	"github.com/nexw/portweave/protocol"
	"github.com/nexw/portweave/tunnel"
)

func wait(t *testing.T, p func() bool) {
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
func cfg() tunnel.NodeConfig {
	return tunnel.NodeConfig{Key: "test-only-key", Ports: map[string]string{"8080": "192.0.2.1:8080"}, Channels: 2, MaxStreams: 8, Heartbeat: 200 * time.Millisecond, QueueTimeout: 100 * time.Millisecond, DialTimeout: time.Second}
}

type fixture struct {
	g      *tunnel.Gateway
	s      *httptest.Server
	cancel context.CancelFunc
	done   chan error
	c      tunnel.NodeConfig
}

func setup(t *testing.T, h http.Handler) *fixture {
	t.Helper()
	backend := httptest.NewServer(h)
	t.Cleanup(backend.Close)
	f := &fixture{g: tunnel.New(), c: cfg(), done: make(chan error, 1)}
	if err := f.g.Register("edge", f.c); err != nil {
		t.Fatal(err)
	}
	f.s = httptest.NewTLSServer(f.g)
	agent, err := client.New(client.Options{URL: "wss" + strings.TrimPrefix(f.s.URL, "https") + "/portweave", Node: "edge", Key: f.c.Key, HTTPClient: f.s.Client(), LocalPorts: map[string]string{"8080": strings.TrimPrefix(backend.URL, "http://")}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	go func() { f.done <- agent.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-f.done:
		case <-time.After(5 * time.Second):
			t.Error("agent failed to shut down")
		}
		f.g.Close()
		f.s.Close()
	})
	wait(t, func() bool { s := f.g.Status(); return len(s) == 1 && s[0].Channels == 2 })
	return f
}
func request(g *tunnel.Gateway, ctx context.Context, body string) (string, error) {
	conn, err := g.Open(ctx, "edge", 8080)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "POST / HTTP/1.1\r\nHost: backend\r\nConnection: close\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
	if _, err = io.WriteString(conn, req); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}
func TestWSSMultiplexingAndIdleHeartbeat(t *testing.T) {
	f := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) }))
	// Idle across several full heartbeat intervals catches the destructive
	// heartbeat/2 read-timeout bug found during upstream research.
	time.Sleep(1100 * time.Millisecond)
	status := f.g.Status()[0]
	if !status.Connected || status.Channels != 2 {
		t.Fatal(status)
	}
	wait(t, func() bool { return f.g.Status()[0].Agent.Channels == 2 })
	body := strings.Repeat("payload-", 32768)
	if got, err := request(f.g, context.Background(), body); err != nil || got != body {
		t.Fatalf("large payload: %v (%d bytes)", err, len(got))
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := request(f.g, context.Background(), "concurrent"); err != nil || got != "concurrent" {
				t.Errorf("concurrent request: %v", err)
			}
		}()
	}
	wg.Wait()
	wait(t, func() bool { return f.g.Status()[0].ActiveStreams == 0 })
	if _, err := f.g.Open(context.Background(), "edge", 22); !errors.Is(err, tunnel.ErrPort) {
		t.Fatal(err)
	}
}
func TestCapacityQueueCancellationAndSlotRelease(t *testing.T) {
	f := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	updated := f.c
	updated.MaxStreams = 1
	if err := f.g.Reconfigure(context.Background(), "edge", updated); err != nil {
		t.Fatal(err)
	}
	a, err := f.g.Open(context.Background(), "edge", 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := f.g.Open(context.Background(), "edge", 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err = f.g.Open(context.Background(), "edge", 8080); !errors.Is(err, tunnel.ErrQueueFull) {
		t.Fatalf("queue: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = f.g.Open(ctx, "edge", 8080); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	a.Close()
	a.Close()
	c, err := f.g.Open(context.Background(), "edge", 8080)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
func TestReloadChannelsAndPortRevocation(t *testing.T) {
	f := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	updated := f.c
	updated.Channels = 3
	if err := f.g.Reconfigure(context.Background(), "edge", updated); err != nil {
		t.Fatal(err)
	}
	wait(t, func() bool { return f.g.Status()[0].Channels == 3 })
	updated.Channels = 1
	if err := f.g.Reconfigure(context.Background(), "edge", updated); err != nil {
		t.Fatal(err)
	}
	wait(t, func() bool { return f.g.Status()[0].Channels == 1 })
	updated.Ports = map[string]string{"9090": "127.0.0.1:9090"}
	if err := f.g.Reconfigure(context.Background(), "edge", updated); err != nil {
		t.Fatal(err)
	}
	if _, err := f.g.Open(context.Background(), "edge", 8080); !errors.Is(err, tunnel.ErrPort) && !errors.Is(err, tunnel.ErrUnavailable) {
		t.Fatal(err)
	}
}
func TestDrainCompletesInflightRequest(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		io.WriteString(w, "finished")
	}))
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	result := make(chan error, 1)
	go func() {
		b, err := request(f.g, context.Background(), "")
		if err == nil && b != "finished" {
			err = errors.New("bad response")
		}
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backend not entered")
	}
	if err := f.g.Drain(context.Background(), "edge", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.g.Open(context.Background(), "edge", 8080); !errors.Is(err, tunnel.ErrUnavailable) {
		t.Fatal(err)
	}
	// Drain must keep processing ping/pong while an in-flight request runs.
	time.Sleep(800 * time.Millisecond)
	if !f.g.Status()[0].Connected {
		t.Fatal("drain lost control heartbeat")
	}
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
	wait(t, func() bool { return !f.g.Status()[0].Connected })
}
func TestDrainDeadlineAbortsInflightRequest(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	f := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { once.Do(func() { close(entered) }); <-r.Context().Done() }))
	result := make(chan error, 1)
	go func() { _, err := request(f.g, context.Background(), ""); result <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backend not entered")
	}
	if err := f.g.Drain(context.Background(), "edge", 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("deadline did not abort request")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain deadline ignored")
	}
}
func TestAuthenticationAndSessionBinding(t *testing.T) {
	g := tunnel.New()
	defer g.Close()
	if err := g.Register("edge", cfg()); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(g)
	defer s.Close()
	for _, h := range []protocol.Hello{{Role: "control", Node: "edge", Key: "wrong"}, {Role: "data", Node: "edge", Key: cfg().Key, Session: "forged", ChannelID: 0}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http"), nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		protocol.Send(ctx, conn, "hello", h)
		_, err = protocol.Receive(ctx, conn)
		conn.CloseNow()
		cancel()
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("expected policy rejection, got %v", err)
		}
	}
}
func TestUnavailableAndConfigValidation(t *testing.T) {
	g := tunnel.New()
	defer g.Close()
	if _, err := g.Open(context.Background(), "unknown", 8080); !errors.Is(err, tunnel.ErrUnavailable) {
		t.Fatal(err)
	}
	c := cfg()
	c.Ports = map[string]string{"080": "localhost:80"}
	if err := g.Register("bad", c); err == nil {
		t.Fatal("bad port accepted")
	}
	if err := g.Register("edge", cfg()); err != nil {
		t.Fatal(err)
	}
	if err := g.Register("edge", cfg()); err == nil {
		t.Fatal("duplicate accepted")
	}
}

var _ net.Conn
