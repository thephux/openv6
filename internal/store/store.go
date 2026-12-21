// Package store persists panel data in SQLite.
package store

import (
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	DB   *sql.DB
	aead cipher.AEAD
}

var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users (
  id INTEGER PRIMARY KEY, username TEXT UNIQUE NOT NULL, pass_hash TEXT NOT NULL,
  role TEXT NOT NULL DEFAULT 'admin', created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (
  token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL, expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS nodes (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, token TEXT UNIQUE NOT NULL,
  entry_host TEXT NOT NULL DEFAULT '', iface TEXT NOT NULL DEFAULT '',
  allow_cidrs TEXT NOT NULL DEFAULT '', is_local INTEGER NOT NULL DEFAULT 0,
  last_seen INTEGER NOT NULL DEFAULT 0, state_json TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS pools (
  id INTEGER PRIMARY KEY, node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  name TEXT NOT NULL, auto INTEGER NOT NULL DEFAULT 0, cidr TEXT NOT NULL DEFAULT '',
  mode TEXT NOT NULL DEFAULT 'addr', created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS proxies (
  id INTEGER PRIMARY KEY, node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  pool_id INTEGER NOT NULL REFERENCES pools(id) ON DELETE CASCADE,
  port INTEGER NOT NULL, protocol TEXT NOT NULL DEFAULT 'both',
  auth_user TEXT NOT NULL DEFAULT '', auth_pass TEXT NOT NULL DEFAULT '',
  subnet INTEGER NOT NULL DEFAULT 0, suffix TEXT NOT NULL,
  ipv4_fallback INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1,
  note TEXT NOT NULL DEFAULT '', tag TEXT NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
  bytes_up INTEGER NOT NULL DEFAULT 0, bytes_down INTEGER NOT NULL DEFAULT 0,
  conns_total INTEGER NOT NULL DEFAULT 0,
  check_at INTEGER NOT NULL DEFAULT 0, check_result TEXT NOT NULL DEFAULT '',
  UNIQUE(node_id, port));
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY, at INTEGER NOT NULL, node_id INTEGER NOT NULL DEFAULT 0,
  level TEXT NOT NULL, message TEXT NOT NULL);
`

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	st := &Store{DB: db}
	if err := st.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if st.aead, err = loadKey(path); err != nil {
		return nil, fmt.Errorf("encryption key: %w", err)
	}
	if err := st.EncryptExisting(); err != nil {
		return nil, fmt.Errorf("encrypt secrets: %w", err)
	}
	return st, nil
}

// migrations are applied in order; never edit or reorder an existing entry.
var migrations = []string{
	// 1: health checks
	`ALTER TABLE proxies ADD COLUMN check_ok INTEGER NOT NULL DEFAULT -1;
	 ALTER TABLE proxies ADD COLUMN check_latency INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE proxies ADD COLUMN check_country TEXT NOT NULL DEFAULT '';
	 ALTER TABLE proxies ADD COLUMN check_org TEXT NOT NULL DEFAULT '';
	 ALTER TABLE proxies ADD COLUMN fail_streak INTEGER NOT NULL DEFAULT 0;
	 CREATE TABLE IF NOT EXISTS checks (
	   id INTEGER PRIMARY KEY, proxy_id INTEGER NOT NULL REFERENCES proxies(id) ON DELETE CASCADE,
	   at INTEGER NOT NULL, ok INTEGER NOT NULL, ip TEXT NOT NULL DEFAULT '', latency INTEGER NOT NULL DEFAULT 0,
	   error TEXT NOT NULL DEFAULT '');
	 CREATE INDEX IF NOT EXISTS checks_proxy ON checks(proxy_id, at);`,
	// 2: profile name shown as the main label of a proxy
	`ALTER TABLE proxies ADD COLUMN label TEXT NOT NULL DEFAULT '';`,
	// 3: sharing scope, VPN bypass, per-node DNS, error codes
	`ALTER TABLE proxies ADD COLUMN scope TEXT NOT NULL DEFAULT 'lan';
	 UPDATE proxies SET scope='any' WHERE auth_user <> '';
	 ALTER TABLE proxies ADD COLUMN check_code TEXT NOT NULL DEFAULT '';
	 ALTER TABLE checks ADD COLUMN code TEXT NOT NULL DEFAULT '';
	 ALTER TABLE nodes ADD COLUMN bypass INTEGER NOT NULL DEFAULT 1;
	 ALTER TABLE nodes ADD COLUMN dns TEXT NOT NULL DEFAULT '';`,
	// 4: pause all proxies of a node (tray / dashboard)
	`ALTER TABLE nodes ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;`,
	// 5: per-proxy limits, sharing over the Internet (relay, UPnP), API tokens
	`ALTER TABLE proxies ADD COLUMN max_conns INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE proxies ADD COLUMN rate_kbps INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE proxies ADD COLUMN relay_node_id INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE proxies ADD COLUMN relay_port INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE nodes ADD COLUMN relay_port INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE nodes ADD COLUMN upnp INTEGER NOT NULL DEFAULT 0;
	 CREATE TABLE IF NOT EXISTS api_tokens (
	   id INTEGER PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, prefix TEXT NOT NULL,
	   created_at INTEGER NOT NULL, last_used INTEGER NOT NULL DEFAULT 0);`,
	// 6: reseller mode: proxies assigned to customer accounts
	`ALTER TABLE proxies ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0;`,
	// 7: network card per proxy ("" = node default)
	`ALTER TABLE proxies ADD COLUMN iface TEXT NOT NULL DEFAULT '';`,
	// 8: where the proxy's IP is (time zone, city, "lat,long") for anti-detect profiles
	`ALTER TABLE proxies ADD COLUMN check_tz TEXT NOT NULL DEFAULT '';
	 ALTER TABLE proxies ADD COLUMN check_city TEXT NOT NULL DEFAULT '';
	 ALTER TABLE proxies ADD COLUMN check_loc TEXT NOT NULL DEFAULT '';`,
	// 9: WireGuard exits. Never detach a proxy implicitly on deletion.
	`CREATE TABLE vpn_subs(id INTEGER PRIMARY KEY AUTOINCREMENT,node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,name TEXT NOT NULL,type TEXT NOT NULL,credentials_encrypted TEXT NOT NULL,created_at INTEGER NOT NULL,fallback INTEGER NOT NULL DEFAULT 0,max_conns INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE vpn_exits(id INTEGER PRIMARY KEY AUTOINCREMENT,sub_id INTEGER NOT NULL REFERENCES vpn_subs(id) ON DELETE CASCADE,name TEXT NOT NULL,endpoint TEXT NOT NULL,country TEXT NOT NULL DEFAULT '',config_encrypted TEXT NOT NULL,last_handshake INTEGER DEFAULT 0,rx INTEGER DEFAULT 0,tx INTEGER DEFAULT 0,latency_ms INTEGER DEFAULT 0,enabled INTEGER NOT NULL DEFAULT 1);
 ALTER TABLE proxies ADD COLUMN tunnel_id INTEGER REFERENCES vpn_exits(id);
 CREATE INDEX vpn_proxy ON proxies(tunnel_id);`,
}

// migrate brings the schema up to date. Each statement runs on its own and
// steps that were already applied (duplicate column, existing table) are
// skipped, so a half-applied or unusual database still upgrades.
func (s *Store) migrate() error {
	if err := s.repairSettings(); err != nil {
		return fmt.Errorf("settings table: %w (%s)", err, s.describe("settings"))
	}
	v, err := strconv.Atoi(s.GetSetting("schema_version", ""))
	if err != nil {
		v = s.inferVersion()
	}
	for i := v; i < len(migrations); i++ {
		for _, stmt := range strings.Split(migrations[i], ";") {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if _, err := s.DB.Exec(stmt); err != nil && !alreadyApplied(err) {
				return fmt.Errorf("migration %d (%s): %w", i+1, firstLine(stmt), err)
			}
		}
		if err := s.SetSetting("schema_version", strconv.Itoa(i+1)); err != nil {
			return fmt.Errorf("save schema version %d: %w (%s)", i+1, err, s.describe("settings"))
		}
	}
	return nil
}

// inferVersion works out the schema version from the columns present when
// the stored version is missing, so data-changing migrations (e.g. 3, which
// sets the sharing scope) never run twice.
func (s *Store) inferVersion() int {
	has := func(table, col string) bool {
		for _, c := range s.columns(table) {
			if strings.EqualFold(c, col) {
				return true
			}
		}
		return false
	}
	switch {
	case has("proxies", "iface"):
		return 7
	case has("proxies", "owner_id"):
		return 6
	case has("proxies", "max_conns"):
		return 5
	case has("nodes", "paused"):
		return 4
	case has("proxies", "scope"):
		return 3
	case has("proxies", "label"):
		return 2
	case has("proxies", "check_ok"):
		return 1
	}
	return 0
}

func alreadyApplied(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "duplicate column") || strings.Contains(m, "already exists")
}

func firstLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 70 {
		s = s[:70] + "…"
	}
	return s
}

func (s *Store) columns(table string) []string {
	rows, err := s.DB.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		out = append(out, n)
	}
	return out
}

func (s *Store) describe(table string) string {
	return table + " columns: " + strings.Join(s.columns(table), ",")
}

// repairSettings rebuilds the settings table if it lacks key/value columns,
// keeping its rows when the shape allows it.
func (s *Store) repairSettings() error {
	cols := s.columns("settings")
	has := map[string]bool{}
	for _, c := range cols {
		has[strings.ToLower(c)] = true
	}
	if has["key"] && has["value"] {
		return nil
	}
	old := fmt.Sprintf("settings_old_%d", time.Now().Unix())
	if len(cols) > 0 {
		if _, err := s.DB.Exec(`ALTER TABLE settings RENAME TO ` + old); err != nil {
			return err
		}
	}
	if _, err := s.DB.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return err
	}
	if len(cols) >= 2 {
		q := func(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }
		_, _ = s.DB.Exec(fmt.Sprintf(`INSERT OR IGNORE INTO settings(key,value) SELECT %s, CAST(%s AS TEXT) FROM %s WHERE %s IS NOT NULL AND %s IS NOT NULL`,
			q(cols[0]), q(cols[1]), q(old), q(cols[0]), q(cols[1])))
	}
	return nil
}

func Now() int64 { return time.Now().Unix() }

func RandomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- settings ----

func (s *Store) GetSetting(k, def string) string {
	var v string
	if err := s.DB.QueryRow(`SELECT value FROM settings WHERE key=?`, k).Scan(&v); err != nil {
		return def
	}
	return s.dec(v)
}

func (s *Store) SetSetting(k, v string) error {
	if sensitiveSettings[k] {
		v = s.enc(v)
	}
	_, err := s.DB.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
	return err
}

// ---- events ----

type Event struct {
	ID      int64  `json:"id"`
	At      int64  `json:"at"`
	NodeID  int64  `json:"node_id"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

func (s *Store) AddEvent(nodeID int64, level, msg string) {
	_, _ = s.DB.Exec(`INSERT INTO events(at,node_id,level,message) VALUES(?,?,?,?)`, Now(), nodeID, level, msg)
	_, _ = s.DB.Exec(`DELETE FROM events WHERE id <= (SELECT id FROM events ORDER BY id DESC LIMIT 1 OFFSET 1000)`)
}

func (s *Store) ListEvents(limit int) ([]Event, error) {
	rows, err := s.DB.Query(`SELECT id,at,node_id,level,message FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.At, &e.NodeID, &e.Level, &e.Message); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
