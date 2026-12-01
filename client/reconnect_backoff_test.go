package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"
)

func TestNewConfiguresTLSSessionCacheWithoutMutatingCaller(t *testing.T) {
	// Default HTTPClient path.
	c, err := New(Options{
		URL:        "wss://example.com/portweave",
		Node:       "edge",
		Key:        "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := c.o.HTTPClient.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("default client transport missing TLS ClientSessionCache")
	}

	// Caller-provided Transport path: must populate cache without mutating caller's config.
	origTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	origTr := &http.Transport{TLSClientConfig: origTLS}
	c2, err := New(Options{
		URL:        "wss://example.com/portweave",
		Node:       "edge",
		Key:        "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
		HTTPClient: &http.Client{Transport: origTr},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr2, ok := c2.o.HTTPClient.Transport.(*http.Transport)
	if !ok || tr2.TLSClientConfig == nil || tr2.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("cloned client transport missing TLS ClientSessionCache")
	}
	if origTLS.ClientSessionCache != nil {
		t.Fatal("caller TLSClientConfig was mutated")
	}
}

func TestPeerCertificateVerifierRunsOnReconnect(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	httpClient := server.Client()
	transport := httpClient.Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	var verified atomic.Int32
	transport.TLSClientConfig.VerifyPeerCertificate = func([][]byte, [][]*x509.Certificate) error {
		verified.Add(1)
		return nil
	}
	c, err := New(Options{
		URL:  "wss" + strings.TrimPrefix(server.URL, "https"),
		Node: "edge", Key: "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp, err := c.o.HTTPClient.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got := verified.Load(); got != 2 {
		t.Fatalf("VerifyPeerCertificate called %d times for two connections, want 2", got)
	}
}

func TestDataBackoffResetsAfterHealthyPeriod(t *testing.T) {
	f := startFixture(t)
	c, err := New(Options{
		URL:        "wss" + strings.TrimPrefix(f.server.URL, "https") + "/ws",
		Node:       "home",
		Key:        "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
		HTTPClient: f.server.Client(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// If backoff failed to reset, 5 disconnects would reach 30ms * 2^4 = 480ms (240ms..480ms jitter).
	// With healthy-period reset, every reconnect stays at 15ms..30ms.
	c.initialBackoff = 30 * time.Millisecond
	c.maxBackoff = time.Second
	c.healthyWindow = 40 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("client shutdown hung")
		}
	}()

	eventually(t, func() bool { _, s, _, _ := f.snapshot(); return s != nil })

	var lastDelay time.Duration
	for i := 0; i < 5; i++ {
		// Keep lane healthy past healthyWindow.
		time.Sleep(60 * time.Millisecond)
		_, sess, _, before := f.snapshot()
		dropAt := time.Now()
		sess.Close()
		eventually(t, func() bool { _, _, _, n := f.snapshot(); return n > before })
		lastDelay = time.Since(dropAt)
	}
	if lastDelay > 180*time.Millisecond {
		t.Fatalf("expected reset backoff (<180ms), got %v on 5th healthy disconnect", lastDelay)
	}
}

func TestControlFlappingBacksOffInsteadOfResettingOnWelcome(t *testing.T) {
	var mu sync.Mutex
	var attempts []time.Time
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if json.Unmarshal(e.Payload, &h) != nil || h.Role != "control" {
			return
		}
		mu.Lock()
		attempts = append(attempts, time.Now())
		mu.Unlock()
		// Send valid welcome, then immediately close to simulate control flapping.
		_ = send(ctx, conn, "welcome", welcome{
			Session:   "flap-session",
			Channels:  1,
			Heartbeat: "1s",
			Config:    &config{Ports: map[string]string{"8080": "127.0.0.1:8080"}, MaxStreams: 8},
		})
	}))
	defer srv.Close()

	c, err := New(Options{
		URL:        "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws",
		Node:       "edge",
		Key:        "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.initialBackoff = 30 * time.Millisecond
	c.maxBackoff = 400 * time.Millisecond
	c.healthyWindow = 500 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(attempts) >= 4
	})

	mu.Lock()
	// Attempt 1->2 waits backoff=60ms (30..60ms), 2->3 waits 120ms (60..120ms), 3->4 waits 240ms (120..240ms).
	// Total elapsed across 4 attempts must exceed what flat 30ms resets would produce (<90ms).
	gap34 := attempts[3].Sub(attempts[2])
	mu.Unlock()
	if gap34 < 100*time.Millisecond {
		t.Fatalf("expected exponential backoff on flapping control (>=100ms), got %v", gap34)
	}
}

func TestControlReconnectWakesBackingOffDataLane(t *testing.T) {
	var allowControl atomic.Bool
	var allowData atomic.Bool
	allowControl.Store(true)
	allowData.Store(true)

	var mu sync.Mutex
	var ctrl *websocket.Conn
	var dataSess *smux.Session
	var controls int
	var dataSessions int
	var rejectedData atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if json.Unmarshal(e.Payload, &h) != nil {
			return
		}
		if h.Role == "control" {
			if !allowControl.Load() {
				conn.Close(websocket.StatusTryAgainLater, "temporarily offline")
				return
			}
			mu.Lock()
			ctrl = conn
			controls++
			mu.Unlock()
			if send(ctx, conn, "welcome", welcome{
				Session:   "shared-session",
				Channels:  1,
				Heartbeat: "1s",
				Config:    &config{Ports: map[string]string{"8080": "127.0.0.1:8080"}, MaxStreams: 8},
			}) != nil {
				return
			}
			for {
				if _, err := receive(ctx, conn); err != nil {
					return
				}
			}
		}
		if !allowData.Load() {
			rejectedData.Add(1)
			conn.Close(websocket.StatusPolicyViolation, "control offline")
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
		mu.Lock()
		dataSess = sess
		dataSessions++
		mu.Unlock()
		<-sess.CloseChan()
	}))
	defer srv.Close()

	c, err := New(Options{
		URL:        "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws",
		Node:       "edge",
		Key:        "secret",
		LocalPorts: map[string]string{"8080": "127.0.0.1:8080"},
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// After 3 data failures, backoff reaches 800ms -> 1.6s (sleeping 800ms..1.6s).
	c.initialBackoff = 100 * time.Millisecond
	c.maxBackoff = 4 * time.Second
	c.healthyWindow = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return dataSessions == 1 && ctrl != nil && dataSess != nil
	})

	// Simulate simultaneous control + data loss; keep both rejected until dataLoop
	// enters a long backoff sleep (>=3 rejected attempts -> next pause 400ms..800ms+).
	allowData.Store(false)
	mu.Lock()
	oldSess := dataSess
	oldCtrl := ctrl
	controlsBefore := controls
	mu.Unlock()
	oldSess.Close()

	// Wait until dataLoop has been rejected 4 times (backoff is now >= 1.6s, sleeping 800ms..1.6s).
	eventually(t, func() bool { return rejectedData.Load() >= 4 })

	// Now allow data and trigger a control reconnect; notifyControlReady must wake dataLoop promptly.
	allowData.Store(true)
	oldCtrl.CloseNow()

	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return controls > controlsBefore
	})
	reconnectedAt := time.Now()
	eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return dataSessions >= 2
	})
	if elapsed := time.Since(reconnectedAt); elapsed > 400*time.Millisecond {
		t.Fatalf("data lane was not woken promptly on control reconnect (took %v)", elapsed)
	}
}
