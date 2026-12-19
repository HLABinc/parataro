package parataro

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Store mirrors store.py. X and One take trusted SQL (one statement, positional
// '?' parameters); callers must pass values separately and never store Canvas
// bodies or credentials. SQLite numbers in rows and Get values are json.Number.
// For binary or NUL-containing columns, select hex(column): sqlite3 -json is
// lossy on their raw bytes.
type Store interface {
	X(ctx context.Context, sql string, args ...any) ([]StoreRow, error)
	One(ctx context.Context, sql string, args ...any) (StoreRow, error)
	Get(ctx context.Context, key string, fallback any) (any, error)
	Put(key string, value any) error
	StartRun(id, trigger string, ctx map[string]any, canvases []StoreCanvas) error
	AddTool(id, tool string) error
	AddUsage(id *string, space, requester string, in, out int64) error
	MonthTokens(ctx context.Context, space *string) (int64, error)
	Note(id, text string) (bool, error)
	RecordPost(channel string, ts, id, threadTS, recipient *string, proactive bool) error
	IsBotPost(ctx context.Context, channel, ts string) (bool, error)
	IsBotThread(ctx context.Context, channel, threadTS string) (bool, error)
	RecordReaction(channel, ts, user, reaction string, added bool) error
	ProactiveStats(ctx context.Context, space, recipient *string) (map[string]StorePostStats, error)
}

type StoreRow map[string]any

// StoreCanvas is run metadata only. It has no place for a Canvas body.
type StoreCanvas struct {
	ID      string  `json:"id"`
	Role    string  `json:"role"`
	Updated *string `json:"updated"`
}

type StorePostStats struct {
	Last24h int     `json:"last_24h"`
	Last7d  int     `json:"last_7d"`
	Latest  *string `json:"latest"`
}

type storeSQLite struct {
	path string
	now  func() time.Time
	sem  chan struct{} // like Python, serialize individual statements, not compound operations
}

// OpenStore initializes the Python plugin's schema and WAL mode. It does not
// hold an open connection, so there is nothing for callers to close.
func OpenStore(path string) (Store, error) {
	return storeOpen(path, time.Now)
}

func storeOpen(path string, now func() time.Time) (Store, error) {
	if path == "" {
		return nil, errors.New("store database path is empty")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	s := &storeSQLite{path: path, now: now, sem: make(chan struct{}, 1)}
	if _, err := s.exec(context.Background(), "PRAGMA journal_mode=WAL;\n"+storeSchema); err != nil {
		return nil, err
	}
	return s, nil
}

// shortcut: one process and new SQLite connection per statement limits throughput; use a persistent driver when the daemon owns the DB.
func (s *storeSQLite) exec(ctx context.Context, script string) ([]byte, error) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.sem }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// No -readonly: opening WAL without its -shm file can require write access.
	cmd := exec.CommandContext(ctx, "sqlite3", "-init", os.DevNull, "-batch", "-bail", "-json", s.path)
	cmd.Stdin = strings.NewReader(".timeout 10000\n" + script + "\n;\n")
	out, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if e, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("sqlite3: %s", strings.TrimSpace(string(e.Stderr)))
		}
		return nil, err
	}
	return out, nil
}

// Only hex digits enter the shell's text expressions; raw strings (including
// quotes, whitespace, NULs and dot commands) never enter the shell script.
func storeBinding(arg any) (string, error) {
	switch v := arg.(type) {
	case nil:
		return "NULL", nil
	case *string:
		return storeBinding(anyOf(v))
	case string:
		return `"CAST(X'` + hex.EncodeToString([]byte(v)) + `' AS TEXT)"`, nil
	case []byte:
		return "X'" + hex.EncodeToString(v) + "'", nil
	case bool:
		if v {
			return "1", nil
		}
		return "0", nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return storeBinding(i)
		}
		f, err := v.Float64()
		if err != nil {
			return "", errors.New("invalid SQLite number")
		}
		return storeBinding(f)
	case float64:
		if math.IsNaN(v) {
			return "NULL", nil // SQLite binds NaN as NULL
		}
		if math.IsInf(v, 1) {
			return "1e999", nil
		}
		if math.IsInf(v, -1) {
			return "-1e999", nil
		}
		return strconv.FormatFloat(v, 'e', -1, 64), nil
	default:
		return "", fmt.Errorf("unsupported SQLite argument type %T", arg)
	}
}

// Match placeholders only outside quoted literals/identifiers and comments.
var storeSQLToken = regexp.MustCompile("'(''|[^'])*'|\"(\"\"|[^\"])*\"|`(``|[^`])*`|\\[[^\\]]*\\]|--[^\n]*|(?s:/\\*.*?\\*/)|\\?[0-9]*|[:@$][a-zA-Z_0-9]+")

func (s *storeSQLite) X(ctx context.Context, sql string, args ...any) ([]StoreRow, error) {
	count := 0
	for _, token := range storeSQLToken.FindAllString(sql, -1) {
		switch token[0] {
		case '?', ':', '@', '$':
			if token != "?" {
				return nil, errors.New("store SQL supports only positional '?' parameters")
			}
			count++
		}
	}
	if count != len(args) {
		return nil, fmt.Errorf("store SQL: got %d arguments, want %d", len(args), count)
	}
	var script strings.Builder
	for i, arg := range args {
		value, err := storeBinding(arg)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&script, ".parameter set ?%d %s\n", i+1, value)
	}
	script.WriteString(sql)
	out, err := s.exec(ctx, script.String())
	if err != nil {
		return nil, err
	}
	rows := []StoreRow{}
	if strings.TrimSpace(string(out)) != "" {
		err = storeDecode(string(out), &rows)
	}
	return rows, err
}

func storeDecode(data string, out any) error {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("unexpected data after store JSON value")
	}
	return nil
}

func (s *storeSQLite) One(ctx context.Context, sql string, args ...any) (StoreRow, error) {
	rows, err := s.X(ctx, sql, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (s *storeSQLite) Get(ctx context.Context, key string, fallback any) (any, error) {
	r, err := s.One(ctx, "SELECT v FROM kv WHERE k=?", key)
	if r == nil || err != nil {
		return fallback, err
	}
	data, ok := r["v"].(string)
	if !ok {
		return nil, errors.New("kv value is not JSON text")
	}
	var value any
	err = storeDecode(data, &value)
	return value, err
}

func (s *storeSQLite) Put(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.X(context.Background(), "INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", key, string(data))
	return err
}

func (s *storeSQLite) seconds() float64 {
	t := s.now()
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

func (s *storeSQLite) StartRun(id, trigger string, ctx map[string]any, canvases []StoreCanvas) error {
	if canvases == nil {
		canvases = []StoreCanvas{}
	}
	data, err := json.Marshal(canvases)
	if err != nil {
		return err
	}
	_, err = s.X(context.Background(), `INSERT OR REPLACE INTO runs(id,started_at,trigger,kind,space,requester,thread_ts,canvases)
VALUES(?,?,?,?,?,?,?,?)`, id, s.seconds(), trigger, ctx["kind"], ctx["space"], ctx["requester"], ctx["thread_ts"], string(data))
	return err
}

func (s *storeSQLite) AddTool(id, tool string) error {
	r, err := s.One(context.Background(), "SELECT tools FROM runs WHERE id=?", id)
	if r == nil || err != nil {
		return err
	}
	tools := []any{}
	if r["tools"] != nil && r["tools"] != "" {
		text, ok := r["tools"].(string)
		if !ok {
			return errors.New("run tools is not JSON text")
		}
		if err := storeDecode(text, &tools); err != nil {
			return err
		}
		if tools == nil {
			return errors.New("run tools is not a JSON array")
		}
	}
	data, err := json.Marshal(append(tools, tool))
	if err != nil {
		return err
	}
	_, err = s.X(context.Background(), "UPDATE runs SET tools=? WHERE id=?", string(data), id)
	return err
}

func (s *storeSQLite) AddUsage(id *string, space, requester string, in, out int64) error {
	if truthyStr(id) {
		if _, err := s.X(context.Background(), "UPDATE runs SET tokens_in=tokens_in+?, tokens_out=tokens_out+? WHERE id=?", in, out, id); err != nil {
			return err
		}
	}
	_, err := s.X(context.Background(), `INSERT INTO usage_month(month,space,requester,tokens_in,tokens_out) VALUES(?,?,?,?,?)
ON CONFLICT(month,space,requester) DO UPDATE SET tokens_in=tokens_in+excluded.tokens_in,
 tokens_out=tokens_out+excluded.tokens_out`, s.now().Local().Format("2006-01"), space, requester, in, out)
	return err
}

func (s *storeSQLite) MonthTokens(ctx context.Context, space *string) (int64, error) {
	month := s.now().Local().Format("2006-01")
	query := "SELECT COALESCE(SUM(tokens_in+tokens_out),0) t FROM usage_month WHERE month=?"
	args := []any{month}
	if space != nil {
		query += " AND space=?"
		args = append(args, *space)
	}
	r, err := s.One(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n := r["t"].(json.Number)
	if total, err := n.Int64(); err == nil {
		return total, nil
	}
	// SQLite can return a REAL sum if a legacy row has REAL usage values.
	total, err := n.Float64()
	if err != nil || total < math.MinInt64 || total >= -float64(math.MinInt64) {
		return 0, errors.New("monthly usage total overflows int64")
	}
	return int64(total), nil
}

func (s *storeSQLite) Note(id, text string) (bool, error) {
	// The CLI's JSON renderer truncates bare TEXT at NUL. Hex preserves the
	// previous note byte for byte, including any embedded NUL from Python.
	r, err := s.One(context.Background(), "SELECT hex(note) AS note FROM runs WHERE id=?", id)
	if r == nil || err != nil {
		return false, err
	}
	prev, err := hex.DecodeString(r["note"].(string))
	if err != nil {
		return false, err
	}
	if len(prev) != 0 {
		text = string(prev) + "\n" + text
	}
	runes := []rune(text)
	if len(runes) > 8000 {
		runes = runes[len(runes)-8000:]
	}
	_, err = s.X(context.Background(), "UPDATE runs SET note=? WHERE id=?", string(runes), id)
	return err == nil, err
}

func (s *storeSQLite) RecordPost(channel string, ts, id, threadTS, recipient *string, proactive bool) error {
	_, err := s.X(context.Background(), `INSERT OR IGNORE INTO posts(channel,ts,run_id,thread_ts,recipient,proactive,posted_at)
VALUES(?,?,?,?,?,?,?)`, channel, ts, id, threadTS, recipient, proactive, s.seconds())
	return err
}

func (s *storeSQLite) IsBotPost(ctx context.Context, channel, ts string) (bool, error) {
	r, err := s.One(ctx, "SELECT 1 FROM posts WHERE channel=? AND ts=?", channel, ts)
	return r != nil, err
}

func (s *storeSQLite) IsBotThread(ctx context.Context, channel, threadTS string) (bool, error) {
	r, err := s.One(ctx, "SELECT 1 FROM posts WHERE channel=? AND (ts=? OR thread_ts=?)", channel, threadTS, threadTS)
	return r != nil, err
}

func (s *storeSQLite) RecordReaction(channel, ts, user, reaction string, added bool) error {
	_, err := s.X(context.Background(), "INSERT INTO reactions(channel,ts,user,reaction,added,at) VALUES(?,?,?,?,?,?)",
		channel, ts, user, reaction, added, s.seconds())
	return err
}

func (s *storeSQLite) ProactiveStats(ctx context.Context, space, recipient *string) (map[string]StorePostStats, error) {
	day := s.seconds() - 86400
	week := s.seconds() - 7*86400
	out := map[string]StorePostStats{}
	for _, scope := range []struct {
		key, column string
		value       *string
	}{{"space", "channel", space}, {"recipient", "recipient", recipient}} {
		if !truthyStr(scope.value) {
			continue
		}
		rows, err := s.X(ctx, "SELECT posted_at FROM posts WHERE proactive=1 AND deleted=0 AND "+scope.column+"=? AND posted_at>=? ORDER BY posted_at DESC",
			scope.value, week)
		if err != nil {
			return nil, err
		}
		stats := StorePostStats{Last7d: len(rows)}
		for i, row := range rows {
			t, err := row["posted_at"].(json.Number).Float64()
			if err != nil {
				return nil, err
			}
			if i == 0 {
				stats.Latest = StoreISO(&t)
			}
			if t >= day {
				stats.Last24h++
			}
		}
		out[scope.key] = stats
	}
	return out, nil
}

// StoreISO formats a Unix timestamp like the plugin, in local time.
func StoreISO(t *float64) *string {
	if t == nil {
		return nil
	}
	return str(time.Unix(int64(math.Floor(*t)), 0).Local().Format("2006-01-02T15:04:05-0700"))
}

const storeSchema = `
CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,           -- Hermes の session_id + turn 開始時刻
  started_at REAL NOT NULL,
  trigger TEXT NOT NULL,         -- message | patrol | timer
  kind TEXT, space TEXT, requester TEXT, thread_ts TEXT,
  canvases TEXT,                 -- [{"id":..,"role":"personal|space","updated":..}]
  tools TEXT DEFAULT '[]',       -- 呼ばれた道具の名前の列
  tokens_in INTEGER DEFAULT 0, tokens_out INTEGER DEFAULT 0,
  note TEXT DEFAULT ''           -- モデルが書き足す自由記述
);
CREATE INDEX IF NOT EXISTS runs_requester ON runs(requester);
CREATE INDEX IF NOT EXISTS runs_space ON runs(space, started_at);
CREATE TABLE IF NOT EXISTS posts (
  channel TEXT NOT NULL, ts TEXT NOT NULL,
  run_id TEXT, thread_ts TEXT, recipient TEXT, proactive INTEGER NOT NULL DEFAULT 0,
  posted_at REAL NOT NULL, deleted INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (channel, ts)
);
CREATE INDEX IF NOT EXISTS posts_channel ON posts(channel, posted_at);
CREATE TABLE IF NOT EXISTS reactions (
  channel TEXT NOT NULL, ts TEXT NOT NULL, user TEXT, reaction TEXT, added INTEGER NOT NULL, at REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS reactions_msg ON reactions(channel, ts);
CREATE TABLE IF NOT EXISTS canvases (
  owner TEXT PRIMARY KEY,        -- 個人は U..., Space は C.../G...
  canvas_id TEXT NOT NULL, role TEXT NOT NULL, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS canvas_cache (
  canvas_id TEXT PRIMARY KEY, content_hash TEXT, fetched_at REAL, size INTEGER, updated REAL
);
CREATE TABLE IF NOT EXISTS patrols (
  space TEXT PRIMARY KEY, job_id TEXT NOT NULL, every_minutes INTEGER NOT NULL,
  watermark TEXT NOT NULL DEFAULT '0', reaction_watermark REAL NOT NULL DEFAULT 0,
  created_by TEXT, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS timers (
  job_id TEXT PRIMARY KEY, space TEXT, thread_ts TEXT, requester TEXT, task TEXT NOT NULL,
  due_at REAL NOT NULL, created_at REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_month (
  month TEXT NOT NULL, space TEXT NOT NULL, requester TEXT NOT NULL,
  tokens_in INTEGER NOT NULL DEFAULT 0, tokens_out INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (month, space, requester)
);
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT);
`
