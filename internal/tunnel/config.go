// Package tunnel runs a WireGuard client entirely in userspace.
package tunnel

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

type Config struct {
	private, peer, psk string
	addresses, dns     []netip.Addr
	allowed            []netip.Prefix
	endpoint           string
	mtu, keepalive     int
}

func key(value string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) != 32 || [32]byte(raw) == [32]byte{} {
		return "", errors.New("invalid WireGuard key")
	}
	return hex.EncodeToString(raw), nil
}

func number(value string, min, max int) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < min || n > max {
		return 0, errors.New("invalid numeric value")
	}
	return n, nil
}

func (c *Config) field(name, value string) error {
	var err error
	switch name {
	case "interface.privatekey":
		c.private, err = key(value)
	case "peer.publickey":
		c.peer, err = key(value)
	case "peer.presharedkey":
		c.psk, err = key(value)
	case "interface.mtu":
		c.mtu, err = number(value, 1280, 9000)
	case "peer.persistentkeepalive":
		c.keepalive, err = number(value, 0, 65535)
	case "peer.endpoint":
		host, port, e := net.SplitHostPort(value)
		if e != nil || host == "" || strings.ContainsAny(host, " \t\r%") {
			return errors.New("invalid endpoint")
		}
		_, err = number(port, 1, 65535)
		c.endpoint = value
	case "interface.address", "interface.dns", "peer.allowedips":
		for _, item := range strings.Split(value, ",") {
			s := strings.TrimSpace(item)
			if name == "peer.allowedips" {
				p, e := netip.ParsePrefix(s)
				if e != nil {
					return errors.New("invalid AllowedIPs")
				}
				c.allowed = append(c.allowed, p.Masked())
				continue
			}
			if name == "interface.address" {
				if p, e := netip.ParsePrefix(s); e == nil {
					s = p.Addr().String()
				}
			}
			a, e := netip.ParseAddr(s)
			if e != nil || a.Zone() != "" || !a.IsGlobalUnicast() {
				return errors.New("invalid address or DNS server")
			}
			if name == "interface.dns" {
				c.dns = append(c.dns, a)
			} else {
				c.addresses = append(c.addresses, a)
			}
		}
	default:
		return errors.New("unsupported WireGuard option")
	}
	return err
}

// Parse accepts a single wg-quick peer. Never include input in errors.
func Parse(data string) (Config, error) {
	c := Config{mtu: 1280}
	section := ""
	seen := map[string]bool{}
	for i, line := range strings.Split(strings.TrimPrefix(data, "\ufeff"), "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		switch strings.ToLower(line) {
		case "[interface]":
			if section != "" {
				return Config{}, errors.New("expected one interface")
			}
			section = "interface"
			continue
		case "[peer]":
			if section != "interface" {
				return Config{}, errors.New("expected one peer after interface")
			}
			section = "peer"
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		name := section + "." + strings.ToLower(strings.TrimSpace(k))
		repeatable := name == "interface.address" || name == "interface.dns" || name == "peer.allowedips"
		if !ok || (seen[name] && !repeatable) {
			return Config{}, fmt.Errorf("invalid or duplicate field at line %d", i+1)
		}
		seen[name] = true
		if err := c.field(name, strings.TrimSpace(v)); err != nil {
			return Config{}, fmt.Errorf("line %d: %w", i+1, err)
		}
	}
	if c.private == "" || c.peer == "" || c.endpoint == "" || len(c.addresses) == 0 || len(c.allowed) == 0 {
		return Config{}, errors.New("missing WireGuard key, endpoint, address or AllowedIPs")
	}
	return c, nil
}
