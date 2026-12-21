package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"openv6/internal/proto"
	"strconv"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

type Client struct {
	stack  *netstack.Net
	dev    *device.Device
	hasDNS bool
}

// Open resolves only the peer on the host. Pin its address before passing
// it to WireGuard so a second lookup cannot change the checked endpoint.
func Open(ctx context.Context, c Config, public func(netip.Addr) bool) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint, err := publicAddress(ctx, c.endpoint, public)
	if err != nil {
		return nil, err
	}
	c.endpoint = endpoint
	return start(c)
}

func publicAddress(ctx context.Context, address string, public func(netip.Addr) bool) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.New("invalid VPN endpoint")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return "", errors.New("cannot resolve VPN endpoint")
	}
	for _, ip := range ips {
		if public(ip.Unmap()) {
			return net.JoinHostPort(ip.Unmap().String(), port), nil
		}
	}
	return "", errors.New("VPN endpoint must be public")
}

func start(c Config) (*Client, error) {
	tun, stack, err := netstack.CreateNetTUN(c.addresses, c.dns, c.mtu)
	if err != nil {
		return nil, err
	}
	dev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "private_key=%s\npublic_key=%s\nendpoint=%s\npersistent_keepalive_interval=%d\n", c.private, c.peer, c.endpoint, c.keepalive)
	if c.psk != "" {
		fmt.Fprintf(&cfg, "preshared_key=%s\n", c.psk)
	}
	for _, p := range c.allowed {
		fmt.Fprintf(&cfg, "allowed_ip=%s\n", p)
	}
	if dev.IpcSet(cfg.String()) != nil || dev.Up() != nil {
		dev.Close()
		return nil, errors.New("cannot start WireGuard peer")
	}
	return &Client{stack: stack, dev: dev, hasDNS: len(c.dns) > 0}, nil
}

func (c *Client) Close() { c.dev.Close() }

func (c *Client) Lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if !c.hasDNS {
		return nil, errors.New("WireGuard config needs DNS for hostname lookups")
	}
	names, err := c.stack.LookupContextHost(ctx, strings.TrimSuffix(host, "."))
	if err != nil {
		return nil, err
	}
	var ips []netip.Addr
	for _, name := range names {
		ip, err := netip.ParseAddr(name)
		if err != nil {
			return nil, err
		}
		ips = append(ips, ip.Unmap())
	}
	return ips, nil
}

// DialContext takes only numeric addresses already checked by proxy policy.
func (c *Client) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	target, err := netip.ParseAddrPort(address)
	if err != nil || network != "tcp" {
		return nil, errors.New("expected a numeric TCP target")
	}
	tcp, err := c.stack.DialContextTCPAddrPort(ctx, target)
	if err != nil {
		return nil, err
	}
	return tcp, nil
}

func (c *Client) Stats() proto.TunnelStats {
	var stats proto.TunnelStats
	data, err := c.dev.IpcGet()
	if err != nil {
		return stats
	}
	for line := range strings.SplitSeq(data, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "last_handshake_time_sec":
			stats.Handshake, _ = strconv.ParseInt(value, 10, 64)
		case "rx_bytes":
			stats.Rx, _ = strconv.ParseInt(value, 10, 64)
		case "tx_bytes":
			stats.Tx, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	return stats
}
