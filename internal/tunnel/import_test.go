package tunnel

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

type relayTransport func(*http.Request) (*http.Response, error)

func (f relayTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMullvadArchive(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32))
	calls := 0
	provider := Mullvad{transport: relayTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var body string
		switch r.Method + " " + r.URL.Path {
		case "GET /www/relays/wireguard/":
			body = fmt.Sprintf(`[{"hostname":"test","active":true,"country_code":"se","pubkey":%q,"ipv4_addr_in":"8.8.8.8"}]`, key)
		case "POST /wg":
			if r.PostFormValue("account") != "1234567890123456" || len(r.PostFormValue("pubkey")) != 44 {
				t.Fatal("invalid registration")
			}
			body = "10.0.0.1/32,fc00::1/128\n"
		default:
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	entries, err := provider.Import(t.Context(), "1234567890123456", "test")
	if err != nil || calls != 2 || len(entries) != 1 || entries[0].Country != "SE" {
		t.Fatal("invalid provider response")
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	file, _ := w.Create("configs/test.conf")
	io.WriteString(file, entries[0].INI)
	w.Close()
	public := func(a netip.Addr) bool { return !a.IsPrivate() }
	xs, err := Import(t.Context(), "", buf.Bytes(), public)
	if err != nil || len(xs) != 1 || xs[0].Name != "test.conf" {
		t.Fatal("archive")
	}
	if _, err = Import(t.Context(), strings.ReplaceAll(entries[0].INI, "8.8.8.8", "10.1.1.1"), nil, public); err == nil {
		t.Fatal("private peer")
	}
}
