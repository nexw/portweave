package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nexw/portweave/client"
)

type ports map[string]string

func (p ports) String() string { return "id=host:port" }
func (p ports) Set(s string) error {
	id, addr, ok := strings.Cut(s, "=")
	if !ok {
		return errors.New("use -port ID=HOST:PORT")
	}
	if _, exists := p[id]; exists {
		return fmt.Errorf("duplicate port ID %s", id)
	}
	p[id] = addr
	return nil
}
func main() {
	if err := run(); err != nil {
		slog.Error("client stopped", "error", err)
		os.Exit(1)
	}
}
func run() error {
	var o client.Options
	var keyFile, caFile string
	flag.StringVar(&o.URL, "server", "", "WSS URL, e.g. wss://tunnel.example.com/portweave")
	flag.StringVar(&o.Node, "node", "", "server-configured node name")
	flag.StringVar(&keyFile, "key-file", "", "file containing node key; otherwise PORTWEAVE_KEY")
	flag.StringVar(&caFile, "ca-file", "", "additional trusted CA PEM (TLS verification remains enabled)")
	flag.BoolVar(&o.AllowInsecureWS, "allow-insecure-ws", false, "allow unencrypted ws:// for local development ONLY")
	flag.DurationVar(&o.DialTimeout, "dial-timeout", 10*time.Second, "handshake/header/local TCP dial timeout")
	p := ports{}
	flag.Var(p, "port", "local allowlist mapping ID=HOST:PORT; repeatable and required")
	flag.Parse()
	o.LocalPorts = p
	o.Key = os.Getenv("PORTWEAVE_KEY")
	if keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return err
		}
		o.Key = strings.TrimRight(string(b), "\r\n")
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return err
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pem) {
			return errors.New("no certificates in CA file")
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		o.HTTPClient = &http.Client{Transport: tr}
	}
	c, err := client.New(o)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = c.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
