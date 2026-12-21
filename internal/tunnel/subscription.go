package tunnel

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const maxConfig = 256 << 10

func readConfig(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxConfig+1))
	if err != nil || len(b) > maxConfig {
		return "", errors.New("cannot read VPN configuration (limit 256 KiB)")
	}
	return strings.TrimSpace(string(b)), nil
}

func decode(s string) (string, error) {
	s = strings.NewReplacer("-", "+", "_", "/", "\r", "", "\n", "").Replace(s)
	b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return "", errors.New("invalid base64 WireGuard subscription")
	}
	return strings.TrimSpace(string(b)), nil
}

// ParseSubscription accepts one wg://<base64 wg-quick config> entry,
// optionally inside a base64 subscription. Refuse ambiguous peer selection.
func ParseSubscription(data string) (Config, error) {
	data = strings.TrimSpace(data)
	if !strings.HasPrefix(data, "wg://") {
		decoded, err := decode(data)
		if err != nil {
			return Config{}, err
		}
		data = decoded
	}
	entry, ok := strings.CutPrefix(data, "wg://")
	if !ok || strings.ContainsAny(entry, "\r\n") {
		return Config{}, errors.New("expected one wg:// entry")
	}
	encoded, _, _ := strings.Cut(entry, "#")
	ini, err := decode(encoded)
	if err != nil {
		return Config{}, err
	}
	return Parse(ini)
}

// Load reads the source from a local file so subscription tokens never
// need to be passed on the command line.
func Load(ctx context.Context, r io.Reader, public func(netip.Addr) bool) (Config, error) {
	data, err := readConfig(r)
	if err != nil {
		return Config{}, err
	}
	if strings.HasPrefix(data, "https://") {
		data, err = fetch(ctx, data, public)
		if err != nil {
			return Config{}, err
		}
	}
	if strings.HasPrefix(data, "wg://") || !strings.Contains(data, "[") {
		return ParseSubscription(data)
	}
	return Parse(data)
}

func fetch(ctx context.Context, source string, public func(netip.Addr) bool) (string, error) {
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", errors.New("invalid HTTPS subscription URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return "", errors.New("invalid HTTPS subscription URL")
	}
	var dialer net.Dialer
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		pinned, err := publicAddress(ctx, address, public)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, pinned)
	}}
	client := http.Client{Timeout: 10 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("VPN subscription request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("VPN subscription returned an unsuccessful response")
	}
	return readConfig(resp.Body)
}
