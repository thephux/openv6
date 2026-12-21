package agent

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/nacl/box"
	"openv6/internal/proto"
	"openv6/internal/proxy"
	"openv6/internal/tunnel"
)

type vpnState struct {
	public, private []byte
	active          map[int64]*runningTunnel
	limits          map[int64]*atomic.Int64
}

type runningTunnel struct {
	spec    proto.TunnelSpec
	client  *tunnel.Client
	latency atomic.Int64
}

func loadVPN(dir string) vpnState {
	if dir == "" {
		return vpnState{}
	}
	path := filepath.Join(dir, "vpn.key")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		key, e := ecdh.X25519().GenerateKey(rand.Reader)
		if e != nil {
			return vpnState{}
		}
		raw = key.Bytes()
		f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return vpnState{}
		}
		_, err = f.Write(raw)
		if f.Close() != nil || err != nil {
			return vpnState{}
		}
	} else if err != nil {
		return vpnState{}
	}
	key, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return vpnState{}
	}
	return vpnState{public: key.PublicKey().Bytes(), private: raw}
}

func (v *vpnState) stats() map[int64]proto.TunnelStats {
	stats := map[int64]proto.TunnelStats{}
	for id, t := range v.active {
		x := t.client.Stats()
		x.LatencyMs = t.latency.Load()
		stats[id] = x
	}
	return stats
}

func (v *vpnState) apply(specs []proto.TunnelSpec) {
	next := map[int64]*runningTunnel{}
	limits := map[int64]*atomic.Int64{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range specs {
		if s.Type != "wireguard" || len(v.private) != 32 {
			continue
		}
		if limits[s.SubID] == nil {
			limits[s.SubID] = v.limits[s.SubID]
			if limits[s.SubID] == nil {
				limits[s.SubID] = new(atomic.Int64)
			}
		}
		if old := v.active[s.ID]; old != nil && old.spec.WGConfig == s.WGConfig {
			old.spec = s
			next[s.ID] = old
			continue
		}
		ciphertext, err := base64.StdEncoding.DecodeString(s.WGConfig)
		if err != nil {
			continue
		}
		plain, ok := box.OpenAnonymous(nil, ciphertext, (*[32]byte)(v.public), (*[32]byte)(v.private))
		if !ok {
			continue
		}
		cfg, err := tunnel.Parse(string(plain))
		if err != nil {
			continue
		}
		client, err := tunnel.Open(ctx, cfg, proxy.PublicTarget)
		if err == nil {
			next[s.ID] = &runningTunnel{spec: s, client: client}
		}
	}
	for id, t := range v.active {
		if next[id] != t {
			t.client.Close()
		}
	}
	v.active = next
	v.limits = limits
}

func (v *vpnState) attach(c *proxy.Config, id int64) {
	c.TunnelID = id
	t := v.active[id]
	if t == nil {
		c.Dial = func(context.Context, string, string) (net.Conn, error) { return nil, proxy.ErrTunnelDown }
		return
	}
	c.TunnelFallback = t.spec.Fallback
	c.GroupActive = v.limits[t.spec.SubID]
	c.GroupLimit = int64(t.spec.MaxConns)
	c.Lookup = t.client.Lookup
	c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		start := time.Now()
		conn, err := t.client.DialContext(ctx, network, address)
		if err == nil {
			t.latency.Store(time.Since(start).Milliseconds())
		}
		return conn, err
	}
}
