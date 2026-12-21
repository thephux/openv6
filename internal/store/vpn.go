package store

import "openv6/internal/proto"

type VPNSub struct {
	ID        int64     `json:"id"`
	NodeID    int64     `json:"node_id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Fallback  bool      `json:"fallback"`
	MaxConns  int       `json:"max_conns"`
	CreatedAt int64     `json:"created_at"`
	Exits     []VPNExit `json:"exits"`
}

type VPNExit struct {
	ID            int64  `json:"id"`
	SubID         int64  `json:"sub_id"`
	Name          string `json:"name"`
	Country       string `json:"country"`
	Endpoint      string `json:"endpoint"`
	Enabled       bool   `json:"enabled"`
	LastHandshake int64  `json:"last_handshake"`
	Rx            int64  `json:"rx"`
	Tx            int64  `json:"tx"`
	Latency       int64  `json:"latency_ms"`
	Sealed        string `json:"-"`
}

func (s *Store) SaveVPN(v *VPNSub, credentials string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if v.ID == 0 {
		result, err := tx.Exec(`INSERT INTO vpn_subs(node_id,name,type,max_conns,fallback,created_at,credentials_encrypted) VALUES(?,?,?,?,?,?,?)`, v.NodeID, v.Name, v.Type, v.MaxConns, v.Fallback, Now(), s.enc(credentials))
		if err != nil {
			return err
		}
		v.ID, _ = result.LastInsertId()
	}
	for _, x := range v.Exits {
		_, err = tx.Exec(`INSERT INTO vpn_exits(sub_id,name,country,endpoint,config_encrypted) VALUES(?,?,?,?,?)`, v.ID, x.Name, x.Country, x.Endpoint, s.enc(x.Sealed))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) VPNs(node int64) ([]*VPNSub, error) {
	rows, err := s.DB.Query(`SELECT id,node_id,name,type,max_conns,fallback,created_at FROM vpn_subs WHERE ?=0 OR node_id=? ORDER BY id`, node, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*VPNSub{}
	byID := map[int64]*VPNSub{}
	for rows.Next() {
		v := &VPNSub{Exits: []VPNExit{}}
		if err = rows.Scan(&v.ID, &v.NodeID, &v.Name, &v.Type, &v.MaxConns, &v.Fallback, &v.CreatedAt); err != nil {
			return nil, err
		}
		list = append(list, v)
		byID[v.ID] = v
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.Query(`SELECT id,sub_id,name,country,endpoint,enabled,last_handshake,rx,tx,latency_ms FROM vpn_exits WHERE sub_id IN (SELECT id FROM vpn_subs WHERE ?=0 OR node_id=?) ORDER BY id`, node, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var x VPNExit
		if err = rows.Scan(&x.ID, &x.SubID, &x.Name, &x.Country, &x.Endpoint, &x.Enabled, &x.LastHandshake, &x.Rx, &x.Tx, &x.Latency); err != nil {
			return nil, err
		}
		if v := byID[x.SubID]; v != nil {
			v.Exits = append(v.Exits, x)
		}
	}
	return list, rows.Err()
}

func (s *Store) Tunnel(node, id int64) (proto.TunnelSpec, error) {
	t := proto.TunnelSpec{ID: id, Type: "wireguard"}
	var encrypted string
	err := s.DB.QueryRow(`SELECT e.config_encrypted,e.sub_id,v.max_conns,v.fallback FROM vpn_exits e JOIN vpn_subs v ON v.id=e.sub_id WHERE e.id=? AND v.node_id=? AND e.enabled=1`, id, node).Scan(&encrypted, &t.SubID, &t.MaxConns, &t.Fallback)
	if err == nil {
		t.WGConfig = s.dec(encrypted)
	}
	return t, err
}

func (s *Store) SaveTunnelStats(node int64, stats map[int64]proto.TunnelStats) error {
	if len(stats) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for id, x := range stats {
		if _, err = tx.Exec(`UPDATE vpn_exits SET last_handshake=?,rx=?,tx=?,latency_ms=? WHERE id=? AND enabled AND sub_id IN (SELECT id FROM vpn_subs WHERE node_id=?)`, x.Handshake, x.Rx, x.Tx, x.LatencyMs, id, node); err != nil {
			return err
		}
	}
	return tx.Commit()
}
