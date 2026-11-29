package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexw/portweave/client"
	"github.com/nexw/portweave/tunnel"
)

// This is a propagation-delay experiment, NOT a real WAN/TCP-loss simulation.
// Delays are scheduled by arrival time, not slept serially for every frame.
type packet struct {
	at time.Time
	b  []byte
}

func relay(ctx context.Context, dst, src net.Conn, delay time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { src.Close() })
	defer stop()
	packets := make(chan packet, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(packets)
		for {
			b := make([]byte, 32768)
			n, err := src.Read(b)
			if n > 0 {
				p := packet{time.Now().Add(delay), b[:n]}
				select {
				case packets <- p:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() { cancel(); src.Close(); <-done }()
	for {
		var p packet
		var ok bool
		select {
		case <-ctx.Done():
			return
		case p, ok = <-packets:
			if !ok {
				return
			}
		}
		if d := time.Until(p.at); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return
			}
		}
		for len(p.b) > 0 {
			n, err := dst.Write(p.b)
			if err != nil {
				return
			}
			p.b = p.b[n:]
		}
	}
}
func proxy(parent context.Context, target string, delay time.Duration) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil {
				a.Close()
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				cctx, ccancel := context.WithCancel(ctx)
				defer ccancel()
				defer a.Close()
				defer b.Close()
				stop := context.AfterFunc(cctx, func() { a.Close(); b.Close() })
				defer stop()
				done := make(chan struct{}, 2)
				go func() { relay(cctx, a, b, delay); done <- struct{}{} }()
				go func() { relay(cctx, b, a, delay); done <- struct{}{} }()
				<-done
				ccancel()
				a.Close()
				b.Close()
				<-done
			}()
		}
	}()
	return ln.Addr().String(), func() { cancel(); ln.Close(); <-acceptDone; wg.Wait() }, nil
}

type readyLog struct {
	mu    sync.Mutex
	count int
	ready chan struct{}
}

func (h *readyLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *readyLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "data channel connected" {
		h.mu.Lock()
		h.count++
		if h.count == 4 {
			close(h.ready)
		}
		h.mu.Unlock()
	}
	return nil
}
func (h *readyLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *readyLog) WithGroup(string) slog.Handler      { return h }
func request(ctx context.Context, g *tunnel.Gateway) error {
	conn, err := g.Open(ctx, "edge", 8080)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: local\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err == nil && string(b) != "ok" {
		return fmt.Errorf("unexpected response")
	}
	return err
}
func run(rtt time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	defer backend.Close()
	g := tunnel.New()
	defer g.Close()
	if err := g.Register("edge", tunnel.NodeConfig{Key: "experiment-only", Channels: 4, Ports: map[string]string{"8080": "127.0.0.1:8080"}, Heartbeat: 5 * time.Second}); err != nil {
		return err
	}
	server := httptest.NewUnstartedServer(g)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	addr, stop, err := proxy(ctx, server.Listener.Addr().String(), rtt/2)
	if err != nil {
		return err
	}
	defer stop()
	transport := server.Client().Transport.(*http.Transport).Clone()
	// The local TCP proxy ACKs locally; add one RTT per new agent socket to
	// model TCP setup separately. All TLS/WS/protocol bytes take the delayed path.
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		t := time.NewTimer(rtt)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	logger := &readyLog{ready: make(chan struct{})}
	agent, err := client.New(client.Options{URL: "wss://" + addr + "/portweave", Node: "edge", Key: "experiment-only", HTTPClient: &http.Client{Transport: transport}, LocalPorts: map[string]string{"8080": strings.TrimPrefix(backend.URL, "http://")}, Logger: slog.New(logger)})
	if err != nil {
		return err
	}
	agentCtx, stopAgent := context.WithCancel(ctx)
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- agent.Run(agentCtx) }()
	defer func() { stopAgent(); <-done; transport.CloseIdleConnections() }()
	select {
	case <-logger.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	cold := time.Since(start)
	// Discard one warm-up request; the seven following requests reuse the pool.
	if err = request(ctx, g); err != nil {
		return err
	}
	samples := make([]time.Duration, 7)
	for i := range samples {
		at := time.Now()
		if err = request(ctx, g); err != nil {
			return err
		}
		samples[i] = time.Since(at)
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	b, _ := json.Marshal(map[string]any{"modeled_rtt_ms": rtt.Milliseconds(), "cold_all_4_lanes_ready_ms": float64(cold.Microseconds()) / 1000, "warm_http_p50_ms": float64(samples[3].Microseconds()) / 1000, "warm_http_min_ms": float64(samples[0].Microseconds()) / 1000, "warm_http_max_ms": float64(samples[6].Microseconds()) / 1000})
	fmt.Println(string(b))
	return nil
}
func main() {
	for _, rtt := range []time.Duration{20 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond} {
		if err := run(rtt); err != nil {
			panic(err)
		}
	}
}
