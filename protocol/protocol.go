// Package protocol defines Portweave's version-1 WebSocket reverse-tunnel wire format.
// The format interoperates with wjzhangq's Caddy WS tunnel projects. This is an
// independent implementation; no source files from those projects are included.
package protocol

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"
)

const Version byte = 1

type Envelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}
type Hello struct {
	Role      string `json:"role"`
	Node      string `json:"node"`
	Key       string `json:"key"`
	Session   string `json:"session,omitempty"`
	ChannelID int    `json:"channel_id,omitempty"`
}
type Config struct {
	Ports       map[string]string `json:"ports"`
	Channels    int               `json:"channels,omitempty"`
	MaxStreams  int               `json:"max_streams_per_conn,omitempty"`
	DialTimeout string            `json:"dial_timeout,omitempty"`
}
type Mux struct {
	Version          int    `json:"version,omitempty"`
	Interval         string `json:"keepalive_interval,omitempty"`
	Timeout          string `json:"keepalive_timeout,omitempty"`
	MaxFrameSize     int    `json:"max_frame_size,omitempty"`
	MaxReceiveBuffer int    `json:"max_receive_buffer,omitempty"`
	MaxStreamBuffer  int    `json:"max_stream_buffer,omitempty"`
}
type Welcome struct {
	Session   string  `json:"session,omitempty"`
	Heartbeat string  `json:"heartbeat,omitempty"`
	Channels  int     `json:"channels,omitempty"`
	ChannelID *int    `json:"channel_id,omitempty"`
	Config    *Config `json:"config,omitempty"`
	Mux       *Mux    `json:"mux,omitempty"`
}
type Ping struct {
	Nonce string `json:"nonce,omitempty"`
	Ts    int64  `json:"ts,omitempty"`
}
type Stats struct {
	Channels        int   `json:"channels"`
	Streams         int   `json:"streams"`
	BytesIn         int64 `json:"bytes_in"`
	BytesOut        int64 `json:"bytes_out"`
	LocalDialErrors int64 `json:"local_dial_errors"`
}
type Drain struct {
	Deadline string `json:"deadline,omitempty"`
}

func Send(ctx context.Context, c *websocket.Conn, typ string, p any) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	raw, err = json.Marshal(Envelope{Type: typ, Payload: raw})
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageBinary, raw)
}
func Receive(ctx context.Context, c *websocket.Conn) (Envelope, error) {
	typ, b, err := c.Read(ctx)
	if err != nil {
		return Envelope{}, err
	}
	if typ != websocket.MessageBinary {
		return Envelope{}, errors.New("expected binary WebSocket frame")
	}
	var e Envelope
	err = json.Unmarshal(b, &e)
	return e, err
}
func ReadHeader(r *bufio.Reader) (uint64, error) {
	v, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	if v != Version {
		return 0, errors.New("unsupported stream version")
	}
	id, err := binary.ReadUvarint(r)
	if err != nil {
		return 0, err
	}
	if id == 0 || id > 65535 {
		return 0, errors.New("invalid stream port ID")
	}
	return id, nil
}
func WriteHeader(w io.Writer, id uint64) error {
	if id == 0 || id > 65535 {
		return errors.New("invalid stream port ID")
	}
	b := binary.AppendUvarint([]byte{Version}, id)
	n, err := w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}
func SmuxConfig(m *Mux) (*smux.Config, error) {
	cfg := smux.DefaultConfig()
	cfg.KeepAliveInterval = 10 * time.Second
	cfg.KeepAliveTimeout = 30 * time.Second
	if m != nil {
		if m.Version != 0 {
			cfg.Version = m.Version
		}
		var err error
		if m.Interval != "" {
			cfg.KeepAliveInterval, err = time.ParseDuration(m.Interval)
			if err != nil {
				return nil, err
			}
		}
		if m.Timeout != "" {
			cfg.KeepAliveTimeout, err = time.ParseDuration(m.Timeout)
			if err != nil {
				return nil, err
			}
		}
		if m.MaxFrameSize != 0 {
			cfg.MaxFrameSize = m.MaxFrameSize
		}
		if m.MaxReceiveBuffer != 0 {
			cfg.MaxReceiveBuffer = m.MaxReceiveBuffer
		}
		if m.MaxStreamBuffer != 0 {
			cfg.MaxStreamBuffer = m.MaxStreamBuffer
		}
	}
	if cfg.MaxReceiveBuffer > 64<<20 || cfg.MaxStreamBuffer > 16<<20 {
		return nil, fmt.Errorf("mux buffers exceed safety limits")
	}
	return cfg, smux.VerifyConfig(cfg)
}
