package panel

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/crypto/nacl/box"
	"openv6/internal/proto"
	"openv6/internal/store"
)

func TestVPNDesiredState(t *testing.T) {
	e := newEnv(t)
	n, _ := e.srv.Store.CreateNode("node", "", false)
	pub, priv, _ := box.GenerateKey(rand.Reader)
	req := proto.SyncRequest{VPNKey: pub[:]}
	e.sync(n.Token, req)
	key := base64.StdEncoding.EncodeToString(priv[:])
	ini := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.0.0.2/32\nDNS=10.0.0.1\n[Peer]\nPublicKey=%s\nEndpoint=8.8.8.8:51820\nAllowedIPs=0.0.0.0/0", key, base64.StdEncoding.EncodeToString(pub[:]))
	url := "/api/vpn-subs"
	entry := "wg://" + base64.StdEncoding.EncodeToString([]byte(ini))
	e.call("POST", url, map[string]any{"name": "vpn", "node_id": n.ID, "type": "wg_config", "source": base64.StdEncoding.EncodeToString([]byte(entry + "#one\n" + entry + "#two")), "max_conns": 4}, nil, 200)
	var subs []store.VPNSub
	e.call("GET", url, nil, &subs, 200)
	if len(subs) != 1 || len(subs[0].Exits) != 2 {
		t.Fatal("missing exits")
	}
	path := fmt.Sprintf("%s/%d", url, subs[0].ID)
	e.call("POST", path+"/proxies", map[string]string{"scope": "local"}, nil, 200)
	r := e.sync(n.Token, req)
	if len(r.Tunnels) != 2 || len(r.Proxies) != 2 || r.Proxies[0].TunnelID != r.Tunnels[0].ID || r.Proxies[0].IP != "" || r.Tunnels[0].MaxConns != 4 {
		t.Fatal("bad desired state")
	}
	sealed, _ := base64.StdEncoding.DecodeString(r.Tunnels[0].WGConfig)
	plain, ok := box.OpenAnonymous(nil, sealed, pub, priv)
	if !ok || string(plain) != ini {
		t.Fatal("not sealed to node")
	}
	var raw string
	e.srv.Store.DB.QueryRow("SELECT config_encrypted FROM vpn_exits LIMIT 1").Scan(&raw)
	if !strings.HasPrefix(raw, "enc1:") {
		t.Fatal("missing master encryption")
	}
	backup, _ := e.srv.Store.Dump("test")
	data, _ := json.Marshal(backup)
	if strings.Contains(string(data), key) {
		t.Fatal("key in backup")
	}
	if err := e.srv.Store.Restore(backup); err != nil {
		t.Fatal(err)
	}
	e.call("POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil, 200)
	old := e.sync(n.Token, proto.SyncRequest{})
	if len(old.Proxies)+len(old.Tunnels) != 0 {
		t.Fatal("legacy leak")
	}
	id := r.Tunnels[0].ID
	req.TunnelStats = map[int64]proto.TunnelStats{id: {Rx: 9, Handshake: 123}}
	e.sync(n.Token, req)
	var xs []store.VPNExit
	e.call("GET", path+"/exits", nil, &xs, 200)
	if xs[0].Rx != 9 || xs[0].LastHandshake != 123 {
		t.Fatal("stats")
	}
	e.call("DELETE", path, nil, nil, 409)
	e.call("PUT", fmt.Sprintf("%s/exits/%d", path, id), map[string]bool{"enabled": false}, nil, 200)
	r = e.sync(n.Token, req)
	if len(r.Tunnels) != 1 || r.Proxies[0].TunnelID != id {
		t.Fatal("disabled exit lost kill switch")
	}
}
