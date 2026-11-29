package portweave

import (
	"testing"

	"github.com/caddyserver/caddy/v2"
)

func TestTransportPortValidation(t *testing.T) {
	for _, port := range []string{"", "0", "08080", "65536", "http", "-1"} {
		if _, err := parsePort(port); err == nil {
			t.Errorf("accepted port %q", port)
		}
	}
	for _, port := range []string{"1", "80", "8080", "65535"} {
		if _, err := parsePort(port); err != nil {
			t.Errorf("rejected %q: %v", port, err)
		}
	}
}
func TestTransportRejectsPartialFixedTarget(t *testing.T) {
	for _, tr := range []Transport{{Node: "edge"}, {Port: "8080"}, {Node: "edge", Port: "0"}, {ResponseHeaderTimeout: -1}} {
		if err := tr.Provision(caddy.Context{}); err == nil {
			t.Error("accepted invalid transport config")
		}
	}
}
