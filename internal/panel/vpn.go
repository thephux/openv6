package panel

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"openv6/internal/proxy"
	"openv6/internal/store"
	"openv6/internal/tunnel"
)

func (s *Server) vpn(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	exit, _ := strconv.ParseInt(r.PathValue("exit"), 10, 64)
	subs, err := s.Store.VPNs(0)
	if err != nil {
		logErr(w, err)
		return
	}
	var sub *store.VPNSub
	for _, v := range subs {
		if v.ID == id {
			sub = v
		}
	}
	if r.PathValue("id") != "" && sub == nil {
		fail(w, 404, "VPN not found")
		return
	}
	exits := strings.Contains(r.Pattern, "/exits")
	if r.Method == "GET" {
		if exits {
			writeJSON(w, 200, sub.Exits)
		} else if sub != nil {
			writeJSON(w, 200, sub)
		} else {
			writeJSON(w, 200, subs)
		}
		return
	}
	var b struct {
		NodeID                               int64 `json:"node_id"`
		Name, Type, Source, Country, Servers string
		Archive                              []byte
		Enabled                              *bool
		Fallback                             *bool
		MaxConns                             *int `json:"max_conns"`
	}
	if r.Method != "DELETE" && json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) != nil {
		fail(w, 400, "invalid VPN data")
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	b.Country = strings.ToUpper(strings.TrimSpace(b.Country))
	if len(b.Country) > 2 || len(b.Name) > 128 || b.MaxConns != nil && (*b.MaxConns < 0 || *b.MaxConns > 100000) {
		fail(w, 400, "invalid VPN settings")
		return
	}
	if r.Method == "POST" {
		if sub == nil {
			if b.Name == "" {
				fail(w, 400, "name required")
				return
			}
			sub = &store.VPNSub{NodeID: b.NodeID, Name: b.Name, Type: b.Type}
			if b.Fallback != nil {
				sub.Fallback = *b.Fallback
			}
			if b.MaxConns != nil {
				sub.MaxConns = *b.MaxConns
			}
		} else {
			sub.Exits = nil
			b.Type = "wg_config"
		}
		node, e := s.Store.GetNode(sub.NodeID)
		if e != nil {
			fail(w, 404, "node not found")
			return
		}
		key := nodeReq(node).VPNKey
		if len(key) != 32 {
			fail(w, 409, "vpn_agent")
			return
		}
		var entries []tunnel.Entry
		var credential string
		switch b.Type {
		case "mullvad":
			var provider tunnel.Provider = tunnel.Mullvad{}
			entries, err = provider.Import(r.Context(), b.Source, b.Servers)
			credential = b.Source
		case "wg_config", "protonvpn", "sub_link":
			if b.Type == "sub_link" {
				if !strings.HasPrefix(b.Source, "https://") || len(b.Archive) > 0 {
					fail(w, 400, "vpn_invalid")
					return
				}
				credential = b.Source
			}
			entries, err = tunnel.Import(r.Context(), b.Source, b.Archive, proxy.PublicTarget)
		default:
			fail(w, 400, "vpn_invalid")
			return
		}
		if err != nil {
			fail(w, 400, "vpn_invalid")
			return
		}
		if credential != "" {
			credential, err = tunnel.Seal(key, credential)
			if err != nil {
				fail(w, 400, "vpn_agent")
				return
			}
		}
		for _, entry := range entries {
			sealed, e := tunnel.Seal(key, entry.INI)
			if e != nil {
				fail(w, 400, "vpn_agent")
				return
			}
			if entry.Country == "" {
				entry.Country = b.Country
			}
			sub.Exits = append(sub.Exits, store.VPNExit{Name: entry.Name, Country: entry.Country, Endpoint: entry.Endpoint, Sealed: sealed})
		}
		if err = s.Store.SaveVPN(sub, credential); err != nil {
			logErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]int64{"id": sub.ID})
		return
	}
	var result sql.Result
	switch {
	case r.Method == "DELETE" && exits:
		result, err = s.Store.DB.Exec(`DELETE FROM vpn_exits WHERE id=? AND sub_id=?`, exit, id)
	case r.Method == "DELETE":
		result, err = s.Store.DB.Exec(`DELETE FROM vpn_subs WHERE id=?`, id)
	case exits:
		result, err = s.Store.DB.Exec(`UPDATE vpn_exits SET name=coalesce(nullif(?,''),name),country=coalesce(nullif(?,''),country),enabled=coalesce(?,enabled) WHERE id=? AND sub_id=?`, b.Name, b.Country, b.Enabled, exit, id)
	default:
		result, err = s.Store.DB.Exec(`UPDATE vpn_subs SET name=coalesce(nullif(?,''),name),max_conns=coalesce(?,max_conns),fallback=coalesce(?,fallback) WHERE id=?`, b.Name, b.MaxConns, b.Fallback, id)
	}
	if err != nil {
		fail(w, 409, "vpn_used")
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		fail(w, 404, "VPN not found")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) mullvadRelays(w http.ResponseWriter, r *http.Request) {
	list, err := (tunnel.Mullvad{}).Relays(r.Context())
	if err != nil {
		fail(w, 502, "vpn_invalid")
		return
	}
	names := []string{}
	for _, relay := range list {
		if relay.Active {
			names = append(names, relay.Hostname)
		}
	}
	writeJSON(w, 200, names)
}
