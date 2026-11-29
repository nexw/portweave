package portweave_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/nexw/portweave/client"
)

func TestLogicalUpstreamsSelectIndependentNodes(t *testing.T) {
	backends := []*httptest.Server{
		httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "first") })),
		httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "second") })),
	}
	for _, b := range backends {
		defer b.Close()
	}
	ingress := free(t)
	text := fmt.Sprintf(`{
 admin off
 auto_https off
 persist_config off
}
:%s {
 handle /portweave {
  route {
   portweave {
    node edge-a {
     key first-test-key
     channels 1
     port 8080
    }
    node edge-b {
     key second-test-key
     channels 1
     port 8080
    }
   }
  }
 }
 handle {
  reverse_proxy edge-a:8080 edge-b:8080 {
   lb_policy round_robin
   transport portweave
  }
 }
}
`, strings.TrimPrefix(ingress, "127.0.0.1:"))
	cfg, _, err := caddyconfig.GetAdapter("caddyfile").Adapt([]byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = caddy.Load(cfg, true); err != nil {
		t.Fatal(err)
	}
	defer caddy.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	results := make(chan error, 2)
	defer func() {
		cancel()
		for i := 0; i < 2; i++ {
			select {
			case <-results:
			case <-time.After(5 * time.Second):
				t.Error("agent shutdown hung")
			}
		}
	}()
	for i, def := range []struct{ node, key string }{{"edge-a", "first-test-key"}, {"edge-b", "second-test-key"}} {
		agent, err := client.New(client.Options{URL: "ws://" + ingress + "/portweave", Node: def.node, Key: def.key, AllowInsecureWS: true, LocalPorts: map[string]string{"8080": strings.TrimPrefix(backends[i].URL, "http://")}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		go func() { results <- agent.Run(ctx) }()
	}
	hc := &http.Client{Timeout: 2 * time.Second}
	seen := map[string]bool{}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := hc.Get("http://" + ingress + "/business")
		if err == nil {
			body, e := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && e == nil {
				seen[string(body)] = true
			}
		}
		if seen["first"] && seen["second"] {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("logical upstreams did not reach both nodes: %v", seen)
}
