package tunnel

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"openv6/internal/proxy"
)

func testKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestParse(t *testing.T) {
	secret := base64.StdEncoding.EncodeToString(testKey(t).Bytes())
	public := base64.StdEncoding.EncodeToString(testKey(t).PublicKey().Bytes())
	data := fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = 10.0.0.2/32, fd00::2/128
DNS = 10.0.0.1
[Peer]
PublicKey = %s
Endpoint = [2001:db8::1]:51820 # comment
AllowedIPs = 0.0.0.0/0, ::/0
PersistentKeepalive = 25
`, secret, public)
	cfg, err := Parse(data)
	if err != nil || len(cfg.addresses) != 2 || len(cfg.allowed) != 2 || len(cfg.dns) != 1 || cfg.keepalive != 25 {
		t.Fatalf("invalid parsed configuration: %v", err)
	}
	for _, bad := range []string{data + "[Peer]", data + "PostUp=example", strings.Replace(data, secret, secret+"invalid", 1), strings.Replace(data, "51820", "65536", 1), strings.Replace(data, "::/0", "oops", 1)} {
		if _, err := Parse(bad); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatal("expected sanitized error")
		}
	}
	entry := "wg://" + base64.RawURLEncoding.EncodeToString([]byte(data)) + "#personal"
	for _, input := range []string{entry, base64.StdEncoding.EncodeToString([]byte(entry))} {
		loaded, err := Load(t.Context(), strings.NewReader(input), proxy.PublicTarget)
		if err != nil || loaded.private != cfg.private || loaded.endpoint != cfg.endpoint {
			t.Fatal("subscription round trip failed")
		}
	}
	for _, input := range []string{entry + "\n" + entry, "http://example.org/token", "https://127.0.0.1/token", "wg://broken"} {
		if _, err := Load(t.Context(), strings.NewReader(input), proxy.PublicTarget); err == nil || strings.Contains(err.Error(), "token") {
			t.Fatal("invalid subscription handling")
		}
	}
	cfg.endpoint = "127.0.0.1:51820"
	if _, err := Open(t.Context(), cfg, proxy.PublicTarget); err == nil {
		t.Fatal("accepted private endpoint")
	}
}

// Both ends use real WireGuard over loopback UDP. The origin exists
// only in the remote userspace stack.
func TestLocalProxyOverWireGuard(t *testing.T) {
	serverKey, clientKey := testKey(t), testKey(t)
	serverIP := netip.MustParseAddr("192.0.2.1")
	clientIP := netip.MustParseAddr("10.0.0.2")
	server, err := start(Config{private: hex.EncodeToString(serverKey.Bytes()), peer: hex.EncodeToString(clientKey.PublicKey().Bytes()), endpoint: "127.0.0.1:1", addresses: []netip.Addr{serverIP}, allowed: []netip.Prefix{netip.PrefixFrom(clientIP, 32)}, mtu: 1280})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	state, err := server.dev.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(state, "listen_port=")
	port, _, _ := strings.Cut(rest, "\n")
	if !found || port == "0" {
		t.Fatal("no UDP port")
	}
	client, err := start(Config{private: hex.EncodeToString(clientKey.Bytes()), peer: hex.EncodeToString(serverKey.PublicKey().Bytes()), endpoint: "127.0.0.1:" + port, addresses: []netip.Addr{clientIP}, allowed: []netip.Prefix{netip.PrefixFrom(serverIP, 32)}, mtu: 1280})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	origin, err := server.stack.ListenTCPAddrPort(netip.AddrPortFrom(serverIP, 8080))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "inside tunnel") })}
	go srv.Serve(origin)
	defer srv.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	localPort := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	manager := proxy.NewManager()
	defer manager.Close()
	config := proxy.Config{ID: 1, Scope: "local", Protocol: "both", Port: localPort, Dial: client.DialContext, Lookup: client.Lookup}
	if errs := manager.Apply([]proxy.Config{config}); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, scheme := range []string{"http", "socks5"} {
		transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: scheme, Host: addr}), DisableKeepAlives: true}
		cl := http.Client{Transport: transport, Timeout: 5 * time.Second}
		res, err := cl.Get("http://192.0.2.1:8080/")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || string(body) != "inside tunnel" {
			t.Fatalf("%s: %s, %v", scheme, body, err)
		}
	}
	if stats := client.Stats(); stats.Handshake == 0 || stats.Rx == 0 || stats.Tx == 0 {
		t.Fatal("missing WireGuard stats")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := client.Lookup(ctx, "localhost"); err == nil {
		t.Fatal("unexpected host DNS fallback")
	}
}
