package tunnel

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/nacl/box"
)

type Entry struct{ Name, Country, Endpoint, INI string }
type Provider interface {
	Import(context.Context, string, string) ([]Entry, error)
}

func Seal(key []byte, plain string) (string, error) {
	if len(key) != 32 {
		return "", errors.New("agent upgrade required")
	}
	data, err := box.SealAnonymous(nil, []byte(plain), (*[32]byte)(key), rand.Reader)
	return base64.StdEncoding.EncodeToString(data), err
}

func Import(ctx context.Context, source string, archive []byte, public func(netip.Addr) bool) ([]Entry, error) {
	var entries []Entry
	var err error
	if len(archive) > 0 {
		z, e := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if e != nil || len(z.File) > 512 {
			return nil, errors.New("invalid archive")
		}
		remaining := maxConfig
		for _, file := range z.File {
			if !strings.HasSuffix(strings.ToLower(file.Name), ".conf") {
				continue
			}
			r, e := file.Open()
			if e != nil {
				return nil, e
			}
			b, e := io.ReadAll(io.LimitReader(r, int64(remaining+1)))
			r.Close()
			remaining -= len(b)
			if e != nil || remaining < 0 {
				return nil, errors.New("invalid archive size")
			}
			entries = append(entries, Entry{Name: path.Base(file.Name), INI: string(b)})
		}
	} else {
		source = strings.TrimSpace(source)
		if strings.HasPrefix(source, "https://") {
			source, err = fetch(ctx, source, public)
			if err != nil {
				return nil, err
			}
		}
		if len(source) > maxConfig {
			return nil, errors.New("too large")
		}
		if strings.Contains(source, "[Interface]") {
			entries = append(entries, Entry{INI: source})
		} else {
			if !strings.HasPrefix(source, "wg://") {
				source, err = decode(source)
				if err != nil {
					return nil, err
				}
			}
			for _, line := range strings.Split(strings.TrimSpace(source), "\n") {
				text, name, _ := strings.Cut(strings.TrimSpace(line), "#")
				encoded, ok := strings.CutPrefix(text, "wg://")
				if !ok {
					return nil, errors.New("expected wg://")
				}
				ini, e := decode(encoded)
				if e != nil {
					return nil, e
				}
				entries = append(entries, Entry{Name: name, INI: ini})
			}
		}
	}
	if len(entries) == 0 || len(entries) > 256 {
		return nil, errors.New("expected 1..256 exits")
	}
	for i, x := range entries {
		cfg, e := Parse(x.INI)
		if e != nil {
			return nil, e
		}
		entries[i].Endpoint = cfg.endpoint
		if x.Name == "" {
			entries[i].Name = cfg.endpoint
		}
		if ap, e := netip.ParseAddrPort(cfg.endpoint); e == nil && !public(ap.Addr().Unmap()) {
			return nil, errors.New("private endpoint")
		}
	}
	return entries, nil
}

type Mullvad struct{ transport http.RoundTripper }

type Relay struct {
	Hostname, Pubkey string
	Active           bool
	Country          string `json:"country_code"`
	IP               string `json:"ipv4_addr_in"`
}

func (m Mullvad) client() *http.Client {
	return &http.Client{Transport: m.transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (m Mullvad) Relays(ctx context.Context) ([]Relay, error) {
	bad := errors.New("Mullvad relay list unavailable")
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.mullvad.net/www/relays/wireguard/", nil)
	res, err := m.client().Do(req)
	if err != nil {
		return nil, bad
	}
	defer res.Body.Close()
	var list []Relay
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&list) != nil {
		return nil, bad
	}
	return list, nil
}

func (m Mullvad) Import(ctx context.Context, account, servers string) ([]Entry, error) {
	bad := errors.New("Mullvad import failed")
	account = strings.ReplaceAll(account, " ", "")
	if len(account) != 16 || strings.Trim(account, "0123456789") != "" {
		return nil, bad
	}
	list, err := m.Relays(ctx)
	if err != nil {
		return nil, bad
	}
	wanted := strings.Fields(strings.ReplaceAll(servers, ",", " "))
	if len(wanted) == 0 || len(wanted) > 32 {
		return nil, bad
	}
	selected := []Relay{}
	for _, r := range list {
		for _, name := range wanted {
			if r.Active && r.Hostname == name {
				ip, e := netip.ParseAddr(r.IP)
				if e != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
					return nil, bad
				}
				if _, e := key(r.Pubkey); e != nil {
					return nil, bad
				}
				selected = append(selected, r)
				break
			}
		}
	}
	if len(selected) != len(wanted) {
		return nil, bad
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	encode := base64.StdEncoding.EncodeToString
	// Use the registration API from Mullvad's official mullvad-wg.sh.
	form := url.Values{"account": {account}, "pubkey": {encode(key.PublicKey().Bytes())}}
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://api.mullvad.net/wg", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := m.client().Do(req)
	if err != nil {
		return nil, bad
	}
	defer res.Body.Close()
	addr, err := io.ReadAll(io.LimitReader(res.Body, 256))
	if err != nil || res.StatusCode != 200 || strings.ContainsAny(strings.TrimSpace(string(addr)), "\r\n") {
		return nil, bad
	}
	var out []Entry
	for _, r := range selected {
		ini := fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = %s\nDNS = 10.64.0.1\n[Peer]\nPublicKey = %s\nEndpoint = %s:51820\nAllowedIPs = 0.0.0.0/0, ::/0\n", encode(key.Bytes()), strings.TrimSpace(string(addr)), r.Pubkey, r.IP)
		cfg, e := Parse(ini)
		if e != nil {
			return nil, bad
		}
		out = append(out, Entry{r.Hostname, strings.ToUpper(r.Country), cfg.endpoint, ini})
	}
	return out, nil
}
