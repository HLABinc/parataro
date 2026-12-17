package parataro

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func storeTestDB(t *testing.T, now func() time.Time) (Store, string) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	path := filepath.Join(t.TempDir(), "plugin-data", "parataro", "data.db")
	if now == nil {
		now = time.Now
	}
	s := storeTestResult(storeOpen(path, now))(t)
	return s, path
}

func storeTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func storeTestResult[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		storeTestOK(t, err)
		return value
	}
}

func storeTestEqual(t *testing.T, got, want any) {
	t.Helper()
	a := storeTestResult(json.Marshal(got))(t)
	b := storeTestResult(json.Marshal(want))(t)
	if !bytes.Equal(a, b) {
		t.Fatalf("got %s; want %s", a, b)
	}
}

func TestStorePythonParity(t *testing.T) {
	data := storeTestResult(os.ReadFile("testdata/store_parity.json"))(t)
	var fixture struct {
		Time       float64
		KV         any
		Snapshot   map[string][]StoreRow
		MonthTotal int64 `json:"month_total"`
		MonthSpace int64 `json:"month_space"`
		Proactive  map[string]StorePostStats
		ISO        string
	}
	storeTestOK(t, storeDecode(string(data), &fixture))
	now := time.Unix(0, int64(fixture.Time*1e9)).Round(time.Microsecond)
	s, path := storeTestDB(t, func() time.Time { return now })
	channel, user, root, linked := "C0123456789", "U0REQ", "1794178409.925219", "1796270744.738879"
	ctx := map[string]any{"kind": "public_channel", "space": channel, "requester": user, "thread_ts": root}

	t.Run("kv", func(t *testing.T) {
		storeTestOK(t, s.Put("notified", true))
		storeTestOK(t, s.Put("notified", fixture.KV))
		storeTestEqual(t, storeTestResult(s.Get(context.Background(), "notified", nil))(t), fixture.KV)
		storeTestEqual(t, storeTestResult(s.Get(context.Background(), "missing", "fallback"))(t), "fallback")
		storeTestOK(t, s.Put("null", nil))
		storeTestEqual(t, storeTestResult(s.Get(context.Background(), "null", "fallback"))(t), nil)
	})
	t.Run("runs-usage-and-notes", func(t *testing.T) {
		storeTestOK(t, s.StartRun("run", "message", ctx, []StoreCanvas{{ID: "FABC", Role: "space"}}))
		storeTestOK(t, s.AddTool("missing", "no-op"))
		storeTestOK(t, s.AddTool("run", "search"))
		storeTestOK(t, s.AddTool("run", "書く"))
		if storeTestResult(s.Note("missing", "no-op"))(t) ||
			!storeTestResult(s.Note("run", "first"))(t) || !storeTestResult(s.Note("run", "second\n行"))(t) {
			t.Fatal("Note return values differ from Python")
		}
		storeTestOK(t, s.AddUsage(str("run"), channel, user, 10, 5))
		storeTestOK(t, s.AddUsage(str("run"), channel, user, 5, 1))
		storeTestOK(t, s.AddUsage(nil, "-", "-", 3, 1))
		storeTestEqual(t, storeTestResult(s.MonthTokens(context.Background(), nil))(t), fixture.MonthTotal)
		storeTestEqual(t, storeTestResult(s.MonthTokens(context.Background(), &channel))(t), fixture.MonthSpace)
		storeTestEqual(t, storeTestResult(s.MonthTokens(context.Background(), str("")))(t), int64(0))
	})
	t.Run("posts-reactions-and-window-stats", func(t *testing.T) {
		storeTestOK(t, s.RecordPost(channel, &linked, str("run"), &root, &user, true))
		storeTestOK(t, s.RecordPost(channel, &linked, str("wrong"), nil, nil, false))
		storeTestOK(t, s.RecordReaction(channel, linked, user, "+1", true))
		storeTestOK(t, s.RecordReaction(channel, linked, user, "+1", false))
		for name, match := range map[string]bool{
			"post": storeTestResult(s.IsBotPost(context.Background(), channel, linked))(t), "thread": storeTestResult(s.IsBotThread(context.Background(), channel, root))(t),
			"root-as-post": storeTestResult(s.IsBotThread(context.Background(), channel, linked))(t), "foreign": !storeTestResult(s.IsBotPost(context.Background(), "C0OTHER", linked))(t),
		} {
			if !match {
				t.Error(name)
			}
		}
		local := storeTestResult(time.Parse("2006-01-02T15:04:05-0700", fixture.ISO))(t).Local().Format("2006-01-02T15:04:05-0700")
		for k, v := range fixture.Proactive {
			v.Latest = &local
			fixture.Proactive[k] = v
		}
		storeTestEqual(t, StoreISO(&fixture.Time), &local)
		storeTestEqual(t, StoreISO(nil), nil)
		storeTestEqual(t, storeTestResult(s.ProactiveStats(context.Background(), &channel, &user))(t), fixture.Proactive)
		storeTestEqual(t, storeTestResult(s.ProactiveStats(context.Background(), nil, str("")))(t), map[string]StorePostStats{})
	})
	t.Run("shared-schema-snapshot", func(t *testing.T) {
		// Match the raw X/One usage in patrol/timer callers.
		storeTestResult(s.X(context.Background(), "INSERT INTO patrols (space,job_id,every_minutes,created_at) VALUES (?,?,?,?)", channel, "j1", 20, fixture.Time))(t)
		storeTestResult(s.X(context.Background(), "INSERT INTO timers (job_id,task,due_at,created_at) VALUES (?,?,?,?)", "j2", "later", fixture.Time, fixture.Time))(t)
		s = storeTestResult(OpenStore(path))(t)
		got := make(map[string][]StoreRow)
		for table := range fixture.Snapshot {
			got[table] = storeTestResult(s.X(context.Background(), "SELECT * FROM "+table+" ORDER BY rowid"))(t)
		}
		for _, key := range []string{"canvases", "tools"} {
			var value any
			storeTestOK(t, storeDecode(got["runs"][0][key].(string), &value))
			got["runs"][0][key] = value
		}
		// Different SQLite builds can format the same REAL with more digits.
		for table, cols := range map[string][]string{"runs": {"started_at"}, "posts": {"posted_at"}, "reactions": {"at"},
			"patrols": {"created_at", "reaction_watermark"}, "timers": {"created_at", "due_at"}} {
			for i, row := range got[table] {
				for _, k := range cols {
					a := storeTestResult(row[k].(json.Number).Float64())(t)
					b := storeTestResult(fixture.Snapshot[table][i][k].(json.Number).Float64())(t)
					if math.Abs(a-b) > 1e-6 {
						t.Fatalf("%s.%s: %f != %f", table, k, a, b)
					}
					row[k] = fixture.Snapshot[table][i][k]
				}
			}
		}
		storeTestEqual(t, got, fixture.Snapshot)
	})
}

func TestStoreParameterBindings(t *testing.T) {
	s, _ := storeTestDB(t, nil)
	for _, tc := range []struct {
		name string
		val  any
		kind string
		want any
	}{
		{"quotes and dot commands", "x');\n.quit\nDROP TABLE kv; -- \" \\ 雪", "text", "x');\n.quit\nDROP TABLE kv; -- \" \\ 雪"},
		{"numeric text", "001", "text", "001"},
		{"empty text", "", "text", ""},
		{"integer", int64(math.MinInt64), "integer", json.Number("-9223372036854775808")},
		{"real", 2.5, "real", json.Number("2.5")},
		{"boolean", true, "integer", json.Number("1")},
		{"nil pointer", (*string)(nil), "null", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := storeTestResult(s.One(context.Background(), "SELECT typeof(value) AS kind, value FROM (SELECT ? AS value) /* ignore\n ? */ -- ?\n", tc.val))(t)
			storeTestEqual(t, r, StoreRow{"kind": tc.kind, "value": tc.want})
		})
	}
	for _, tc := range []struct {
		val  any
		kind string
	}{{"a\x00b", "text"}, {[]byte{'a', 0, 'b'}, "blob"}} {
		r := storeTestResult(s.One(context.Background(), "SELECT typeof(value) AS kind, hex(value) AS hex FROM (SELECT ? AS value)", tc.val))(t)
		storeTestEqual(t, r, StoreRow{"kind": tc.kind, "hex": "610062"})
	}
	for _, tc := range []struct {
		query string
		args  []any
	}{{"SELECT ?", nil}, {"SELECT '?'", []any{"too many"}}, {"SELECT ?", []any{struct{}{}}}, {"SELECT :named", nil}, {"SELECT broken", nil}} {
		if _, err := s.X(context.Background(), tc.query, tc.args...); err == nil {
			t.Errorf("accepted invalid call: %s", tc.query)
		}
	}
	storeTestOK(t, s.Put("weird\x00key", "value\x00suffix"))
	storeTestEqual(t, storeTestResult(s.Get(context.Background(), "weird\x00key", nil))(t), "value\x00suffix")
}

func TestStoreReplacementAndWindows(t *testing.T) {
	now := time.Date(2026, 8, 10, 0, 0, 0, 0, time.Local)
	s, _ := storeTestDB(t, func() time.Time { return now })
	storeTestOK(t, s.StartRun("r", "message", nil, nil))
	storeTestResult(s.Note("r", "old\x00text"))(t)
	storeTestResult(s.Note("r", "new"))(t)
	r := storeTestResult(s.One(context.Background(), "SELECT hex(note) AS note FROM runs WHERE id=?", "r"))(t)
	storeTestEqual(t, r["note"], fmt.Sprintf("%X", "old\x00text\nnew"))
	long := strings.Repeat("界", 8001)
	storeTestResult(s.Note("r", long))(t)
	r = storeTestResult(s.One(context.Background(), "SELECT note FROM runs WHERE id=?", "r"))(t)
	storeTestEqual(t, r["note"], strings.Repeat("界", 8000))
	storeTestOK(t, s.AddTool("r", "old"))
	storeTestOK(t, s.AddUsage(str("r"), "C1", "U1", 1, 2))
	storeTestOK(t, s.StartRun("r", "timer", nil, nil))
	r = storeTestResult(s.One(context.Background(), "SELECT trigger, tools, note, tokens_in, canvases FROM runs WHERE id=?", "r"))(t)
	storeTestEqual(t, r, StoreRow{"trigger": "timer", "tools": "[]", "note": "", "tokens_in": json.Number("0"), "canvases": "[]"})

	for i, tc := range []struct {
		age                int64
		proactive, deleted bool
	}{{0, false, false}, {0, true, true}, {86400, true, false}, {7 * 86400, true, false}, {7*86400 + 1, true, false}} {
		storeTestResult(s.X(context.Background(), "INSERT INTO posts(channel,ts,proactive,deleted,posted_at) VALUES(?,?,?,?,?)", "C1", fmt.Sprint(i), tc.proactive, tc.deleted, now.Unix()-tc.age))(t)
	}
	stats := storeTestResult(s.ProactiveStats(context.Background(), str("C1"), str("U1")))(t)
	latest := now.Add(-24 * time.Hour).Format("2006-01-02T15:04:05-0700")
	storeTestEqual(t, stats, map[string]StorePostStats{"space": {1, 2, &latest}, "recipient": {}})
	if !storeTestResult(s.IsBotPost(context.Background(), "C1", "1"))(t) {
		t.Fatal("deleted posts still count for ownership")
	}
	storeTestOK(t, s.RecordPost("C1", nil, nil, nil, nil, false)) // Slack upload may not return a timestamp
	storeTestEqual(t, storeTestResult(s.One(context.Background(), "SELECT COUNT(*) n FROM posts"))(t)["n"], json.Number("5"))
	now = now.AddDate(0, 1, 0)
	storeTestEqual(t, storeTestResult(s.MonthTokens(context.Background(), nil))(t), int64(0))
}

func TestStoreWALConcurrentWriters(t *testing.T) {
	now := time.Date(2026, 3, 15, 12, 0, 0, 0, time.Local)
	s, path := storeTestDB(t, func() time.Time { return now })
	other := storeTestResult(storeOpen(path, func() time.Time { return now }))(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			writer := []Store{s, other}[i%2]
			if err := writer.AddUsage(nil, "-", "-", 2, 1); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	storeTestEqual(t, storeTestResult(s.MonthTokens(context.Background(), nil))(t), int64(24))
	storeTestEqual(t, storeTestResult(s.One(context.Background(), "PRAGMA journal_mode"))(t)["journal_mode"], "wal")
}

func TestStorePythonSharedWAL(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is unavailable")
	}
	s, path := storeTestDB(t, nil) // Go initializes the schema, then both use it.
	source := storeTestResult(filepath.Abs("../../hermes/plugins/parataro/store.py"))(t)
	cmd := exec.Command("python3", "-I", "-B", "-c", `
from pathlib import Path
import runpy, sqlite3, sys
m = runpy.run_path(sys.argv[1]); path = Path(sys.argv[2])
g = sqlite3.connect(path)
p = sqlite3.connect(':memory:'); p.executescript(m['SCHEMA'])
schema = 'SELECT type, name, sql FROM sqlite_schema ORDER BY type, name'
assert g.execute(schema).fetchall() == p.execute(schema).fetchall()
g.close(); p.close()
s = m['Store'](path)
assert s.one('PRAGMA journal_mode')[0] == 'wal'
s.put('from Python', {'nil': None, 'msg': '共有', 'count': 9007199254740993})
s.start_run('py-run', 'message', {'space': 'C0PY'}, [{'id': 'FPY', 'role': 'space', 'updated': None}])
s.add_tool('py-run', 'python')
s.record_reaction('C0PY', '1', 'U0PY', '+1', True)
print('ready', flush=True)
assert input() == 'check'
assert s.get('from Go') == {'text': "引用'\n.database\x00", 'count': 9007199254740993}
assert s.one('SELECT v FROM kv WHERE k=?', ('from Python',)) is not None
assert s.one('SELECT tokens_in,note FROM runs WHERE id=?', ('py-run',))[:] == (5, '追記')
assert s.is_bot_thread('C0PY', '1')
print('checked', flush=True)
`, source, path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin := storeTestResult(cmd.StdinPipe())(t)
	stdout := storeTestResult(cmd.StdoutPipe())(t)
	storeTestOK(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	lines := bufio.NewScanner(stdout)
	if !lines.Scan() || lines.Text() != "ready" {
		_ = cmd.Wait()
		t.Fatalf("Python could not initialize shared WAL: %s", stderr.String())
	}
	if entries := storeTestResult(filepath.Glob(path + "-wal"))(t); !slices.Contains(entries, path+"-wal") {
		t.Fatal("the Python process did not keep the WAL open")
	}
	storeTestEqual(t, storeTestResult(s.Get(context.Background(), "from Python", nil))(t), map[string]any{"nil": nil, "msg": "共有", "count": json.Number("9007199254740993")})
	storeTestEqual(t, storeTestResult(s.One(context.Background(), "SELECT tools FROM runs WHERE id=?", "py-run"))(t)["tools"], `["python"]`)
	storeTestEqual(t, storeTestResult(s.One(context.Background(), "SELECT reaction FROM reactions WHERE channel=?", "C0PY"))(t)["reaction"], "+1")
	storeTestOK(t, s.Put("from Go", map[string]any{"text": "引用'\n.database\x00", "count": int64(9007199254740993)}))
	storeTestOK(t, s.AddUsage(str("py-run"), "C0PY", "U0PY", 5, 6))
	storeTestResult(s.Note("py-run", "追記"))(t)
	storeTestOK(t, s.RecordPost("C0PY", str("2"), str("py-run"), str("1"), nil, false))
	storeTestResult(fmt.Fprintln(stdin, "check"))(t)
	storeTestOK(t, stdin.Close())
	if !lines.Scan() || lines.Text() != "checked" {
		_ = cmd.Wait()
		t.Fatalf("Python could not read Go writes: %s", stderr.String())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Python: %v: %s", err, stderr.String())
	}
}

func TestStoreContextDuringLockWait(t *testing.T) {
	s, _ := storeTestDB(t, nil)
	sq := s.(*storeSQLite)
	sq.sem <- struct{}{}
	defer func() { <-sq.sem }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.One(ctx, "SELECT 1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("One error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("One waited %s, want prompt deadline", elapsed)
	}
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	start = time.Now()
	if _, err := s.One(canceled, "SELECT 1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("One error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("One waited %s, want prompt cancellation", elapsed)
	}
}
