package tunnel_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nexw/portweave/protocol"
	"github.com/nexw/portweave/tunnel"
	"github.com/xtaci/smux"
)

func handshake(t *testing.T, ctx context.Context, url string, h protocol.Hello) (*websocket.Conn, protocol.Welcome) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = protocol.Send(ctx, conn, "hello", h); err != nil {
		conn.CloseNow()
		t.Fatal(err)
	}
	e, err := protocol.Receive(ctx, conn)
	if err != nil {
		conn.CloseNow()
		t.Fatal(err)
	}
	var w protocol.Welcome
	if e.Type != "welcome" || json.Unmarshal(e.Payload, &w) != nil {
		conn.CloseNow()
		t.Fatal("invalid welcome")
	}
	return conn, w
}
func answerPings(ctx context.Context, c *websocket.Conn) {
	for {
		e, err := protocol.Receive(ctx, c)
		if err != nil {
			return
		}
		if e.Type == "ping" {
			if protocol.Send(ctx, c, "pong", e.Payload) != nil {
				return
			}
		}
	}
}
func TestControlReconnectPreservesStreamAndGraceExpiryClearsSession(t *testing.T) {
	g := tunnel.New()
	defer g.Close()
	c := cfg()
	c.Channels = 1
	if err := g.Register("edge", c); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(g)
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctrl, w := handshake(t, ctx, url, protocol.Hello{Role: "control", Node: "edge", Key: c.Key})
	defer ctrl.CloseNow()
	go answerPings(ctx, ctrl)
	data, _ := handshake(t, ctx, url, protocol.Hello{Role: "data", Node: "edge", Key: c.Key, Session: w.Session, ChannelID: 0})
	defer data.CloseNow()
	muxCfg, _ := protocol.SmuxConfig(nil)
	mux, err := smux.Client(websocket.NetConn(ctx, data, websocket.MessageBinary), muxCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	wait(t, func() bool { return g.Status()[0].Channels == 1 })
	stream, err := g.Open(ctx, "edge", 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	peer, err := mux.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	peer.SetDeadline(time.Now().Add(4 * time.Second))
	reader := bufio.NewReader(peer)
	if id, err := protocol.ReadHeader(reader); err != nil || id != 8080 {
		t.Fatal(id, err)
	}
	ctrl.CloseNow()
	wait(t, func() bool { return !g.Status()[0].Connected })
	if _, err := g.Open(ctx, "edge", 8080); err != tunnel.ErrUnavailable {
		t.Fatal(err)
	}
	restored, w2 := handshake(t, ctx, url, protocol.Hello{Role: "control", Node: "edge", Key: c.Key})
	defer restored.CloseNow()
	go answerPings(ctx, restored)
	if w.Session != w2.Session {
		t.Fatal("session changed inside grace window")
	}
	if g.Status()[0].Channels != 1 {
		t.Fatal("healthy data channel was discarded")
	}
	if _, err = io.WriteString(stream, "still-alive"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len("still-alive"))
	if _, err = io.ReadFull(reader, b); err != nil || string(b) != "still-alive" {
		t.Fatal(err)
	}
	restored.CloseNow()
	wait(t, func() bool { s := g.Status()[0]; return !s.Connected && s.Channels == 0 })
	fresh, w3 := handshake(t, ctx, url, protocol.Hello{Role: "control", Node: "edge", Key: c.Key})
	defer fresh.CloseNow()
	if w3.Session == w.Session {
		t.Fatal("expired session was reused")
	}
}
