// Package portweave registers the Portweave Caddy modules. Build with xcaddy:
// xcaddy build --with github.com/nexw/portweave
package portweave

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/nexw/portweave/tunnel"
)

func init() {
	caddy.RegisterModule(App{})
	caddy.RegisterModule(Handler{})
	caddy.RegisterModule(Transport{})
	httpcaddyfile.RegisterHandlerDirective("portweave", func(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
		var handler Handler
		err := handler.UnmarshalCaddyfile(h.Dispenser)
		return &handler, err
	})
}

// App owns one registry per Caddy configuration lifecycle. A Caddy reload
// creates a new registry and reconnects agents; it is not in-place hot reload.
type App struct{ gateway *tunnel.Gateway }

func (App) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "portweave", New: func() caddy.Module { return new(App) }}
}
func (a *App) Provision(caddy.Context) error { a.gateway = tunnel.New(); return nil }
func (a *App) Start() error                  { return nil }
func (a *App) Stop() error                   { return a.gateway.Close() }

type Node struct {
	Key          string            `json:"key"`
	Ports        map[string]string `json:"ports"`
	Channels     int               `json:"channels,omitempty"`
	MaxStreams   int               `json:"max_streams_per_conn,omitempty"`
	Heartbeat    caddy.Duration    `json:"heartbeat,omitempty"`
	QueueTimeout caddy.Duration    `json:"queue_timeout,omitempty"`
	DialTimeout  caddy.Duration    `json:"dial_timeout,omitempty"`
}

func (n Node) config() tunnel.NodeConfig {
	return tunnel.NodeConfig{Key: n.Key, Ports: n.Ports, Channels: n.Channels, MaxStreams: n.MaxStreams, Heartbeat: time.Duration(n.Heartbeat), QueueTimeout: time.Duration(n.QueueTimeout), DialTimeout: time.Duration(n.DialTimeout)}
}

type Handler struct {
	Nodes   map[string]Node `json:"nodes"`
	gateway *tunnel.Gateway
}

func (Handler) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.portweave", New: func() caddy.Module { return new(Handler) }}
}
func (h *Handler) Provision(ctx caddy.Context) error {
	a, err := ctx.App("portweave")
	if err != nil {
		return err
	}
	h.gateway = a.(*App).gateway
	if len(h.Nodes) == 0 {
		return errors.New("portweave requires at least one node")
	}
	for name, n := range h.Nodes {
		if err = h.gateway.Register(name, n.config()); err != nil {
			return fmt.Errorf("node %s: %w", name, err)
		}
	}
	return nil
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request, _ caddyhttp.Handler) error {
	h.gateway.ServeHTTP(w, r)
	return nil
}
func (h *Handler) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	h.Nodes = map[string]Node{}
	for d.Next() {
		if d.NextArg() {
			return d.ArgErr()
		}
		for d.NextBlock(0) {
			if d.Val() != "node" {
				return d.Err("expected node block")
			}
			args := d.RemainingArgs()
			if len(args) != 1 {
				return d.ArgErr()
			}
			name := args[0]
			if _, exists := h.Nodes[name]; exists {
				return d.Errf("duplicate node %q", name)
			}
			n := Node{Ports: map[string]string{}}
			for d.NextBlock(1) {
				option := d.Val()
				args := d.RemainingArgs()
				if option == "port" {
					if len(args) < 1 || len(args) > 2 {
						return d.ArgErr()
					}
					addr := "127.0.0.1:" + args[0]
					if len(args) == 2 {
						addr = args[1]
					}
					if _, ok := n.Ports[args[0]]; ok {
						return d.Err("duplicate port")
					}
					n.Ports[args[0]] = addr
					continue
				}
				if len(args) != 1 {
					return d.ArgErr()
				}
				switch option {
				case "key":
					n.Key = args[0]
				case "channels", "max_streams_per_conn":
					num, err := strconv.Atoi(args[0])
					if err != nil {
						return d.Err("invalid capacity")
					}
					if option == "channels" {
						n.Channels = num
					} else {
						n.MaxStreams = num
					}
				case "heartbeat", "queue_timeout", "dial_timeout":
					v, err := time.ParseDuration(args[0])
					if err != nil || v <= 0 {
						return d.Err("timeout must be positive")
					}
					switch option {
					case "heartbeat":
						n.Heartbeat = caddy.Duration(v)
					case "queue_timeout":
						n.QueueTimeout = caddy.Duration(v)
					case "dial_timeout":
						n.DialTimeout = caddy.Duration(v)
					}
				default:
					return d.Errf("unknown node option %q", option)
				}
			}
			h.Nodes[name] = n
		}
	}
	return nil
}

type Transport struct {
	Node                  string         `json:"node,omitempty"`
	Port                  string         `json:"port,omitempty"`
	ResponseHeaderTimeout caddy.Duration `json:"response_header_timeout,omitempty"`
	rt                    *http.Transport
}

func (Transport) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.reverse_proxy.transport.portweave", New: func() caddy.Module { return new(Transport) }}
}
func (t *Transport) Provision(ctx caddy.Context) error {
	// With no explicit target, Caddy's upstream address is the logical node:port.
	// The fixed-target form remains supported for existing configurations.
	if (t.Node == "") != (t.Port == "") {
		return errors.New("specify both node and port, or neither")
	}
	if t.Node != "" {
		if _, err := parsePort(t.Port); err != nil {
			return err
		}
	}
	if t.ResponseHeaderTimeout < 0 {
		return errors.New("response header timeout cannot be negative")
	}
	a, err := ctx.App("portweave")
	if err != nil {
		return err
	}
	gateway := a.(*App).gateway
	t.rt = &http.Transport{
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: time.Duration(t.ResponseHeaderTimeout),
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			node, port := t.Node, t.Port
			if node == "" {
				var err error
				node, port, err = net.SplitHostPort(address)
				if err != nil || node == "" {
					return nil, errors.New("tunnel upstream must be node:port")
				}
			}
			id, err := parsePort(port)
			if err != nil {
				return nil, err
			}
			// Resolve only through the registry: never DNS or a direct TCP dial.
			return gateway.Open(ctx, node, id)
		},
	}
	return nil
}
func parsePort(port string) (uint64, error) {
	id, err := strconv.ParseUint(port, 10, 16)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != port {
		return 0, errors.New("invalid transport port")
	}
	return id, nil
}

func (t *Transport) Cleanup() error {
	if t.rt != nil {
		t.rt.CloseIdleConnections()
	}
	return nil
}
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The external connection is HTTPS, but the target HTTP service receives
	// HTTP/1.1 through the already encrypted WSS channel. This is not a generic TCP listener.
	r := req.Clone(req.Context())
	r.URL.Scheme = "http"
	resp, err := t.rt.RoundTrip(r)
	if errors.Is(err, tunnel.ErrUnavailable) || errors.Is(err, tunnel.ErrQueueFull) {
		body := err.Error()
		return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}, "Retry-After": {"1"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: req}, nil
	}
	return resp, err
}
func (t *Transport) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		args := d.RemainingArgs()
		if len(args) > 1 {
			return d.ArgErr()
		}
		if len(args) == 1 {
			var ok bool
			t.Node, t.Port, ok = strings.Cut(args[0], ":")
			if !ok {
				return d.Err("use node:port")
			}
		}
		for d.NextBlock(0) {
			option := d.Val()
			a := d.RemainingArgs()
			if len(a) != 1 {
				return d.ArgErr()
			}
			switch option {
			case "node":
				t.Node = a[0]
			case "port":
				t.Port = a[0]
			case "response_header_timeout":
				v, err := time.ParseDuration(a[0])
				if err != nil || v < 0 {
					return d.Err("invalid timeout")
				}
				t.ResponseHeaderTimeout = caddy.Duration(v)
			default:
				return d.Errf("unknown transport option %q", option)
			}
		}
	}
	return nil
}

var (
	_ caddy.App                   = (*App)(nil)
	_ caddy.Provisioner           = (*App)(nil)
	_ caddy.Provisioner           = (*Handler)(nil)
	_ caddyfile.Unmarshaler       = (*Handler)(nil)
	_ caddyhttp.MiddlewareHandler = (*Handler)(nil)
	_ caddy.Provisioner           = (*Transport)(nil)
	_ caddy.CleanerUpper          = (*Transport)(nil)
	_ http.RoundTripper           = (*Transport)(nil)
	_ caddyfile.Unmarshaler       = (*Transport)(nil)
)
