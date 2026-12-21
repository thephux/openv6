package agent

import (
	"encoding/base64"
	"fmt"
	"testing"

	"openv6/internal/proto"
	"openv6/internal/proxy"
	"openv6/internal/tunnel"
)

func TestVPNReconcile(t *testing.T) {
	dir := t.TempDir()
	v := loadVPN(dir)
	peer := loadVPN(t.TempDir())
	ini := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.0.0.2/32\n[Peer]\nPublicKey=%s\nEndpoint=8.8.8.8:51820\nAllowedIPs=0.0.0.0/0", base64.StdEncoding.EncodeToString(v.private), base64.StdEncoding.EncodeToString(peer.public))
	sealed, _ := tunnel.Seal(v.public, ini)
	specs := []proto.TunnelSpec{{ID: 1, Type: "wireguard", WGConfig: sealed}}
	v = loadVPN(dir)
	defer v.apply(nil)
	v.apply(specs)
	first := v.active[1]
	if first == nil {
		t.Fatal("not started")
	}
	v.apply(specs)
	if first != v.active[1] || len(v.stats()) != 1 {
		t.Fatal("restarted")
	}
	v.apply(nil)
	var c proxy.Config
	v.attach(&c, 1)
	if c.Dial == nil || c.Lookup != nil || len(v.active) != 0 {
		t.Fatal("missing kill switch")
	}
	peer.apply(specs)
	if len(peer.active) != 0 {
		t.Fatal("wrong key worked")
	}
}
