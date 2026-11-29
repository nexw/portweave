package portweave_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	_ "github.com/nexw/portweave"
	"github.com/nexw/portweave/client"
)

func free(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}
func TestCaddyfileAndSingleListenerReverseProxy(t *testing.T) {
	for _, tc := range []struct{ name, upstream, transport string }{
		{"logical-upstream", "edge:8080", "transport portweave"},
		{"fixed-target-inline", "portweave.invalid:80", "transport portweave edge:8080"},
		{"fixed-target-block", "portweave.invalid:80", "transport portweave {\n node edge\n port 8080\n response_header_timeout 5s\n }"},
	} {
		t.Run(tc.name, func(t *testing.T) { testSingleListener(t, tc.upstream, tc.transport) })
	}
}

func testSingleListener(t *testing.T, upstream, transport string) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "public.example" {
			t.Errorf("Host not preserved: %s", r.Host)
		}
		io.Copy(w, r.Body)
	}))
	defer backend.Close()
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
    node edge {
     key integration-test-only
     channels 2
     max_streams_per_conn 8
     heartbeat 200ms
     queue_timeout 100ms
     port 8080
    }
   }
  }
 }
 handle {
  reverse_proxy %s {
   %s
  }
 }
}
`, strings.TrimPrefix(ingress, "127.0.0.1:"), upstream, transport)
	adapter := caddyconfig.GetAdapter("caddyfile")
	cfg, warnings, err := adapter.Adapt([]byte(text), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range warnings {
		t.Log(w.Message)
	}
	if err = caddy.Load(cfg, true); err != nil {
		t.Fatal(err)
	}
	defer caddy.Stop()
	httpClient := &http.Client{Timeout: 3 * time.Second}
	resp, err := httpClient.Get("http://" + ingress + "/business")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("offline status %d", resp.StatusCode)
	}
	c, err := client.New(client.Options{URL: "ws://" + ingress + "/portweave", Node: "edge", Key: "integration-test-only", AllowInsecureWS: true, LocalPorts: map[string]string{"8080": strings.TrimPrefix(backend.URL, "http://")}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("agent shutdown hung")
		}
	}()
	payload := strings.Repeat("through-caddy-", 20000)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest("POST", "http://"+ingress+"/business", strings.NewReader(payload))
		req.Host = "public.example"
		resp, err := httpClient.Do(req)
		if err == nil {
			b, e := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 && e == nil && string(b) == payload {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("Caddy end-to-end proxy failed")
}
func TestExampleCaddyfile(t *testing.T) {
	t.Setenv("PORTWEAVE_KEY", "example-test-only")
	text, err := os.ReadFile("examples/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = caddyconfig.GetAdapter("caddyfile").Adapt(text, nil); err != nil {
		t.Fatal(err)
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, snippet, ok := strings.Cut(string(readme), "```caddyfile\n")
	if !ok {
		t.Fatal("README has no quick-start Caddyfile")
	}
	snippet, _, ok = strings.Cut(snippet, "```")
	if !ok {
		t.Fatal("unclosed README code fence")
	}
	if _, _, err = caddyconfig.GetAdapter("caddyfile").Adapt([]byte(snippet), nil); err != nil {
		t.Fatal(err)
	}
}

func TestCaddyfileRejectsUnknownOptions(t *testing.T) {
	text := `http://localhost:18081 {
 route {
  portweave {
   node edge {
    key test
    mystery 1
    port 8080
   }
  }
 }
}`
	if _, _, err := caddyconfig.GetAdapter("caddyfile").Adapt([]byte(text), nil); err == nil {
		t.Fatal("unknown option accepted")
	}
}
