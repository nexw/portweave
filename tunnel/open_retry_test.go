package tunnel

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/protocol"
	"github.com/xtaci/smux"
)

func newControlSentinel() *websocket.Conn { return new(websocket.Conn) }

// failingWriteConn blocks reads until Close so smux keeps the session open,
// while every Write fails immediately to simulate a half-open broken lane.
type failingWriteConn struct {
	closed chan struct{}
}

func (c *failingWriteConn) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}
func (c *failingWriteConn) Write([]byte) (int, error) { return 0, errors.New("broken lane write") }
func (c *failingWriteConn) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}
func (c *failingWriteConn) LocalAddr() net.Addr              { return dummyAddr("local") }
func (c *failingWriteConn) RemoteAddr() net.Addr             { return dummyAddr("remote") }
func (c *failingWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *failingWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *failingWriteConn) SetWriteDeadline(time.Time) error { return nil }

type dummyAddr string

func (a dummyAddr) Network() string { return "pipe" }
func (a dummyAddr) String() string  { return string(a) }

func TestOpenEvictsBrokenLaneAndRetriesHealthyLane(t *testing.T) {
	g := New()
	defer g.Close()
	err := g.Register("edge", NodeConfig{
		Key:          "test-key",
		Ports:        map[string]string{"8080": "127.0.0.1:8080"},
		Channels:     2,
		MaxStreams:   8,
		Heartbeat:    200 * time.Millisecond,
		QueueTimeout: 2 * time.Second,
		DialTimeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	muxCfg, err := protocol.SmuxConfig(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Lane 0: appears open (!IsClosed), but writes fail immediately.
	brokenConn := &failingWriteConn{closed: make(chan struct{})}
	brokenMux, err := smux.Server(brokenConn, muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer brokenMux.Close()

	// Lane 1: real healthy smux pair.
	srvConn, cliConn := net.Pipe()
	healthySrv, err := smux.Server(srvConn, muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer healthySrv.Close()
	healthyCli, err := smux.Client(cliConn, muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer healthyCli.Close()

	// Accept streams on healthy client and echo payload after reading stream header.
	go func() {
		for {
			s, err := healthyCli.AcceptStream()
			if err != nil {
				return
			}
			go func(s *smux.Stream) {
				defer s.Close()
				br := bufio.NewReader(s)
				if _, err := protocol.ReadHeader(br); err != nil {
					return
				}
				io.Copy(s, br)
			}(s)
		}
	}()

	n, ok := g.get("edge")
	if !ok {
		t.Fatal("missing node")
	}
	n.mu.Lock()
	n.session = "test-session"
	// Set a non-nil control sentinel; Open only checks n.control != nil.
	n.control = newControlSentinel()
	n.lanes[0] = &lane{id: 0, mux: brokenMux, active: 0}
	// Give healthy lane active=1 so least-active selection deterministically tries lane 0 first.
	n.lanes[1] = &lane{id: 1, mux: healthySrv, active: 1}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.control = nil
		n.mu.Unlock()
	}()

	conn, err := g.Open(context.Background(), "edge", 8080)
	if err != nil {
		t.Fatalf("Open should fail over to healthy lane, got error: %v", err)
	}
	defer conn.Close()

	if _, err := io.WriteString(conn, "ping-after-failover"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("ping-after-failover"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping-after-failover" {
		t.Fatalf("unexpected echo: %q", string(buf))
	}

	if !brokenMux.IsClosed() {
		t.Fatal("broken lane mux was not closed")
	}
	st := g.Status()[0]
	if st.Channels != 1 {
		t.Fatalf("expected 1 healthy channel after eviction, got %d", st.Channels)
	}
	// 1 pre-existing synthetic active count on lane 1 + 1 opened stream.
	if st.ActiveStreams != 2 {
		t.Fatalf("expected 2 active streams (1 synthetic + 1 opened), got %d", st.ActiveStreams)
	}
	conn.Close()
	st = g.Status()[0]
	if st.ActiveStreams != 1 {
		t.Fatalf("expected reservation release back to 1, got %d", st.ActiveStreams)
	}
}

func TestOpenReturnsPromptlyWhenOnlyLaneIsBroken(t *testing.T) {
	g := New()
	defer g.Close()
	err := g.Register("edge", NodeConfig{
		Key:          "test-key",
		Ports:        map[string]string{"8080": "127.0.0.1:8080"},
		Channels:     1,
		MaxStreams:   8,
		Heartbeat:    200 * time.Millisecond,
		QueueTimeout: 2 * time.Second,
		DialTimeout:  time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	muxCfg, err := protocol.SmuxConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	brokenConn := &failingWriteConn{closed: make(chan struct{})}
	brokenMux, err := smux.Server(brokenConn, muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer brokenMux.Close()

	n, _ := g.get("edge")
	n.mu.Lock()
	n.session = "test-session"
	n.control = newControlSentinel()
	n.lanes[0] = &lane{id: 0, mux: brokenMux}
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.control = nil
		n.mu.Unlock()
	}()

	start := time.Now()
	_, err = g.Open(context.Background(), "edge", 8080)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected Open to fail on broken sole lane")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Open blocked too long (%v) instead of failing promptly", elapsed)
	}
	if !brokenMux.IsClosed() {
		t.Fatal("broken sole lane was not closed")
	}
	if st := g.Status()[0]; st.Channels != 0 || st.ActiveStreams != 0 {
		t.Fatalf("expected 0 channels and 0 active streams, got %+v", st)
	}
}
