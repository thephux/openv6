package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestTunnelKillSwitch(t *testing.T) {
	calls := 0
	cfg := Config{IPv4Fallback: true, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		calls++
		if network != "tcp" || addr != "192.0.2.1:443" {
			t.Fatalf("unexpected target %s", addr)
		}
		return nil, errors.New("unavailable")
	}}
	// No manager: falling through to system DNS would panic.
	l := &listener{}
	for _, host := range []string{"example.org", "192.0.2.1"} {
		_, err := l.dial(t.Context(), &cfg, host, 443)
		if Classify(err) != "tunnel_down" {
			t.Fatalf("%s: %v", host, err)
		}
	}
	cfg.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil
	}
	for _, host := range []string{"example.org", "::ffff:127.0.0.1", "64:ff9b::a9fe:a9fe", "169.254.169.254"} {
		if _, err := l.dial(t.Context(), &cfg, host, 443); !errors.Is(err, ErrBlocked) {
			t.Fatalf("%s: %v", host, err)
		}
	}
	if calls != 1 {
		t.Fatalf("got %d tunnel calls", calls)
	}
}
