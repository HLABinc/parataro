package parataro

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var rpcTestNow = time.Unix(1794178409, 125000000)

func rpcTestCore(t *testing.T) (*Core, Store) {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI is unavailable")
	}
	now := rpcTestNow
	store, err := storeOpen(filepath.Join(t.TempDir(), "data.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return &Core{Store: store, Now: func() time.Time { return now }}, store
}

func rpcOneRow(t *testing.T, store Store, sql string, args ...any) StoreRow {
	t.Helper()
	row, err := store.One(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil {
		t.Fatalf("query returned no row: %s", sql)
	}
	return row
}

func rpcNoRow(t *testing.T, store Store, sql string, args ...any) bool {
	t.Helper()
	row, err := store.One(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	return row == nil
}

func rpcMustOK(t *testing.T, res map[string]any, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatalf("CallRPC error: %v", err)
	}
	if res["ok"] != true {
		t.Fatalf("CallRPC result = %v, want ok true", res)
	}
	return res
}

func rpcMustFail(t *testing.T, res map[string]any, err error, wantErr string) {
	t.Helper()
	if err != nil {
		t.Fatalf("CallRPC error = %v, want domain error %q", err, wantErr)
	}
	if res["ok"] != false {
		t.Fatalf("CallRPC result = %v, want ok false", res)
	}
	msg, _ := res["error"].(string)
	if !strings.Contains(msg, wantErr) {
		t.Fatalf("CallRPC error = %q, want it to contain %q", msg, wantErr)
	}
}

type rpcSpyStore struct {
	Store
	calls int
}

func (s *rpcSpyStore) X(context.Context, string, ...any) ([]StoreRow, error) {
	s.calls++
	return nil, errors.New("spy: unexpected X")
}

func (s *rpcSpyStore) One(context.Context, string, ...any) (StoreRow, error) {
	s.calls++
	return nil, errors.New("spy: unexpected One")
}

func (s *rpcSpyStore) AddTool(string, string) error {
	s.calls++
	return errors.New("spy: unexpected AddTool")
}

func (s *rpcSpyStore) AddUsage(*string, string, string, int64, int64) error {
	s.calls++
	return errors.New("spy: unexpected AddUsage")
}

func (s *rpcSpyStore) RecordReaction(string, string, string, string, bool) error {
	s.calls++
	return errors.New("spy: unexpected RecordReaction")
}

func TestRPCPatrolOps(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)

	spy := &rpcSpyStore{}
	spyCore := &Core{Store: spy}
	for _, op := range []string{"patrol_get", "patrol_delete"} {
		res, err := spyCore.CallRPC(ctx, RPCRequest{Op: op})
		rpcMustFail(t, res, err, contextMissingError)
	}
	res, err := spyCore.CallRPC(ctx, RPCRequest{Op: "patrol_upsert",
		Args: map[string]any{"job_id": "j", "every_minutes": 1}})
	rpcMustFail(t, res, err, contextMissingError)
	if spy.calls != 0 {
		t.Fatalf("missing context touched Store %d times", spy.calls)
	}

	denied := []*CallContext{
		{Space: str("C1"), Requester: str("U1"), CanPostToSpace: false},
		{Space: str(""), Requester: str("U1"), CanPostToSpace: true},
		{Requester: str("U1"), CanPostToSpace: true},
	}
	for i, cc := range denied {
		for _, op := range []string{"patrol_get", "patrol_delete"} {
			res, err = core.CallRPC(ctx, RPCRequest{Op: op, Context: cc})
			rpcMustFail(t, res, err, "見回りは Space の中でだけ設定できます")
		}
		res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_upsert", Context: cc,
			Args: map[string]any{"job_id": "j", "every_minutes": 1}})
		rpcMustFail(t, res, err, "見回りは Space の中でだけ設定できます")
		_ = i
	}
	if !rpcNoRow(t, store, "SELECT 1 FROM patrols") {
		t.Fatal("denied patrol op changed the database")
	}

	cc := &CallContext{Space: str("C1"), Requester: str("U1"), CanPostToSpace: true}
	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_get", Context: cc})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true, "job_id": nil, "found": false})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_upsert", Context: cc,
		Args: map[string]any{"job_id": "job-1", "every_minutes": 15, "watermark": "100.000001"}})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true, "job_id": "job-1", "every_minutes": 15})
	sameJSON(t, rpcOneRow(t, store, `SELECT space, job_id, every_minutes, watermark, reaction_watermark,
 created_by, created_at FROM patrols WHERE space=?`, "C1"), map[string]any{
		"space": "C1", "job_id": "job-1", "every_minutes": 15, "watermark": "100.000001",
		"reaction_watermark": json.Number("0.0"), "created_by": "U1", "created_at": 1794178409.125,
	})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_get", Context: cc})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true, "job_id": "job-1", "found": true})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_upsert", Context: cc,
		Args: map[string]any{"job_id": "job-2", "every_minutes": 5}})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true, "job_id": "job-2", "every_minutes": 5})
	row := rpcOneRow(t, store, `SELECT job_id, watermark, reaction_watermark, created_by, created_at
 FROM patrols WHERE space=?`, "C1")
	sameJSON(t, row, map[string]any{
		"job_id": "job-2", "watermark": "1794178409.125000", "reaction_watermark": json.Number("0.0"),
		"created_by": "U1", "created_at": 1794178409.125,
	})
	if count := rpcOneRow(t, store, "SELECT COUNT(*) AS n FROM patrols"); rpcIntNumber(t, count["n"]) != 1 {
		t.Fatalf("patrol_upsert did not replace the row: %v", count)
	}

	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_delete", Context: cc})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true})
	res, err = core.CallRPC(ctx, RPCRequest{Op: "patrol_get", Context: cc})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true, "job_id": nil, "found": false})
	if !rpcNoRow(t, store, "SELECT 1 FROM patrols") {
		t.Fatal("patrol_delete left a row behind")
	}

	badArgs := map[string]map[string]any{
		"missing-job":    {"every_minutes": 5},
		"empty-job":      {"job_id": "", "every_minutes": 5},
		"nonstring-job":  {"job_id": 7, "every_minutes": 5},
		"missing-every":  {"job_id": "j"},
		"string-every":   {"job_id": "j", "every_minutes": "5"},
		"float-every":    {"job_id": "j", "every_minutes": 1.5},
		"zero-every":     {"job_id": "j", "every_minutes": 0},
		"negative-every": {"job_id": "j", "every_minutes": -1},
		"bool-every":     {"job_id": "j", "every_minutes": true},
		"nonstring-mark": {"job_id": "j", "every_minutes": 1, "watermark": 5},
	}
	for name, args := range badArgs {
		t.Run("patrol_upsert/"+name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "patrol_upsert", Args: args, Context: cc})
			rpcMustFail(t, res, err, "invalid ")
			if spy.calls != 0 {
				t.Fatalf("invalid args touched Store %d times", spy.calls)
			}
		})
	}
}

func rpcIntNumber(t *testing.T, v any) int64 {
	t.Helper()
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("value %v is %T, want json.Number", v, v)
	}
	i, err := n.Int64()
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestRPCTimerInsert(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)
	valid := map[string]any{"job_id": "t1", "task": "hello"}
	cc := &CallContext{Space: str("C1"), Requester: str("U1"), CanPostToSpace: true, ThreadTS: str("111.222")}

	res, err := (&Core{Store: &rpcSpyStore{}}).CallRPC(ctx, RPCRequest{Op: "timer_insert", Args: valid})
	rpcMustFail(t, res, err, contextMissingError)

	badArgs := map[string]map[string]any{
		"missing-job":      {"task": "hello"},
		"empty-job":        {"job_id": "", "task": "hello"},
		"nonstring-job":    {"job_id": 1, "task": "hello"},
		"missing-task":     {"job_id": "t1"},
		"empty-task":       {"job_id": "t1", "task": ""},
		"whitespace-task":  {"job_id": "t1", "task": "  \t\n"},
		"nonstring-task":   {"job_id": "t1", "task": 1},
		"nonstring-thread": {"job_id": "t1", "task": "hello", "thread_ts": 1},
	}
	for name, args := range badArgs {
		t.Run("timer_insert/"+name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "timer_insert", Args: args, Context: cc})
			want := "invalid "
			if name == "empty-task" || name == "whitespace-task" {
				want = "task が空です"
			}
			rpcMustFail(t, res, err, want)
			if spy.calls != 0 {
				t.Fatalf("invalid args touched Store %d times", spy.calls)
			}
		})
	}
	for name, badCC := range map[string]*CallContext{
		"no-space-no-requester": {Space: str("C1"), CanPostToSpace: false},
		"nil-space-no-req":      {CanPostToSpace: true},
	} {
		t.Run("timer_insert/"+name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "timer_insert", Args: valid, Context: badCC})
			rpcMustFail(t, res, err, "宛先がありません")
			if spy.calls != 0 {
				t.Fatalf("destination denial touched Store %d times", spy.calls)
			}
		})
	}

	res, err = core.CallRPC(ctx, RPCRequest{Op: "timer_insert", Context: cc,
		Args: map[string]any{"job_id": "t1", "task": "  hello  "}})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true})
	sameJSON(t, rpcOneRow(t, store, `SELECT space, thread_ts, requester, task, due_at, created_at
 FROM timers WHERE job_id=?`, "t1"), map[string]any{
		"space": "C1", "thread_ts": "111.222", "requester": "U1", "task": "hello",
		"due_at": 1794178409.125, "created_at": 1794178409.125,
	})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "timer_insert", Context: cc,
		Args: map[string]any{"job_id": "t2", "task": "explicit", "thread_ts": "999.000"}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, "SELECT thread_ts FROM timers WHERE job_id=?", "t2"),
		map[string]any{"thread_ts": "999.000"})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "timer_insert", Context: cc,
		Args: map[string]any{"job_id": "t3", "task": "empty thread", "thread_ts": ""}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, "SELECT thread_ts FROM timers WHERE job_id=?", "t3"),
		map[string]any{"thread_ts": "111.222"})

	dmCC := &CallContext{Space: str("C1"), Requester: str("U1"), CanPostToSpace: false}
	res, err = core.CallRPC(ctx, RPCRequest{Op: "timer_insert", Context: dmCC,
		Args: map[string]any{"job_id": "t4", "task": "later"}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT space, thread_ts, requester, task FROM timers WHERE job_id=?`, "t4"),
		map[string]any{"space": nil, "thread_ts": nil, "requester": "U1", "task": "later"})

	requesterOnly := &CallContext{Requester: str("U1"), CanPostToSpace: true}
	res, err = core.CallRPC(ctx, RPCRequest{Op: "timer_insert", Context: requesterOnly,
		Args: map[string]any{"job_id": "t5", "task": "requester only"}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT space, thread_ts, requester FROM timers WHERE job_id=?`, "t5"),
		map[string]any{"space": nil, "thread_ts": nil, "requester": "U1"})
}

func TestRPCTimerCancelAndDelete(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)
	now := 1794178409.125
	setup := []struct {
		id, space, thread, requester, task string
	}{
		{"t1", "C1", "1.1", "U1", "task1"},
		{"t2", "C2", "2.2", "U2", "task2"},
		{"t3", "C3", "3.3", "U2", "task3"},
	}
	for _, r := range setup {
		if _, err := store.X(ctx, `INSERT INTO timers(job_id,space,thread_ts,requester,task,due_at,created_at)
VALUES(?,?,?,?,?,?,?)`, r.id, r.space, r.thread, r.requester, r.task, now, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.X(ctx, `INSERT INTO timers(job_id,space,thread_ts,requester,task,due_at,created_at)
VALUES(?,?,?,?,?,?,?)`, "t-null", "C1", nil, nil, "task-null", now, now); err != nil {
		t.Fatal(err)
	}

	for _, op := range []string{"timer_check_cancel", "timer_delete"} {
		res, err := (&Core{Store: &rpcSpyStore{}}).CallRPC(ctx, RPCRequest{Op: op, Args: map[string]any{"job_id": "t1"}})
		rpcMustFail(t, res, err, contextMissingError)
	}
	ccU1 := &CallContext{Requester: str("U1"), Space: str("C1"), CanPostToSpace: false}
	spy := &rpcSpyStore{}
	for _, op := range []string{"timer_check_cancel", "timer_delete"} {
		for _, args := range []map[string]any{
			{},
			{"job_id": ""},
			{"job_id": 1},
			{"job_id": nil},
		} {
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: op, Args: args, Context: ccU1})
			rpcMustFail(t, res, err, "invalid job_id")
		}
	}
	if spy.calls != 0 {
		t.Fatalf("invalid job_id touched Store %d times", spy.calls)
	}

	check := func(op string, cc *CallContext, jobID string) map[string]any {
		t.Helper()
		res, err := core.CallRPC(ctx, RPCRequest{Op: op, Args: map[string]any{"job_id": jobID}, Context: cc})
		rpcMustOK(t, res, err)
		return res
	}

	res := check("timer_check_cancel", ccU1, "nope")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": false, "found": false})
	res = check("timer_delete", ccU1, "nope")
	sameJSON(t, res, map[string]any{"ok": true, "deleted": false})

	res = check("timer_check_cancel", ccU1, "t1")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": true, "found": true})
	if rpcNoRow(t, store, "SELECT 1 FROM timers WHERE job_id=?", "t1") {
		t.Fatal("timer_check_cancel deleted the row")
	}
	res = check("timer_delete", ccU1, "t1")
	sameJSON(t, res, map[string]any{"ok": true, "deleted": true})
	if !rpcNoRow(t, store, "SELECT 1 FROM timers WHERE job_id=?", "t1") {
		t.Fatal("timer_delete kept the row")
	}

	ccSpace := &CallContext{Requester: str("U9"), Space: str("C2"), CanPostToSpace: true}
	res = check("timer_check_cancel", ccSpace, "t2")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": true, "found": true})
	res = check("timer_delete", ccSpace, "t2")
	sameJSON(t, res, map[string]any{"ok": true, "deleted": true})

	ccDenied := &CallContext{Requester: str("U9"), Space: str("C2"), CanPostToSpace: true}
	res = check("timer_check_cancel", ccDenied, "t3")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": false, "found": true})
	res = check("timer_delete", ccDenied, "t3")
	sameJSON(t, res, map[string]any{"ok": true, "deleted": false})
	if rpcNoRow(t, store, "SELECT 1 FROM timers WHERE job_id=?", "t3") {
		t.Fatal("denied timer_delete removed the row")
	}

	ccSameSpaceNoPost := &CallContext{Requester: str("U9"), Space: str("C3"), CanPostToSpace: false}
	res = check("timer_check_cancel", ccSameSpaceNoPost, "t3")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": false, "found": true})

	ccNil := &CallContext{CanPostToSpace: false}
	res = check("timer_check_cancel", ccNil, "t-null")
	sameJSON(t, res, map[string]any{"ok": true, "allowed": true, "found": true})
	res = check("timer_delete", ccNil, "t-null")
	sameJSON(t, res, map[string]any{"ok": true, "deleted": true})
}

func TestRPCAddTool(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)
	if err := store.StartRun("r1", "message", map[string]any{"kind": "dm"}, nil); err != nil {
		t.Fatal(err)
	}
	res, err := core.CallRPC(ctx, RPCRequest{Op: "add_tool", Args: map[string]any{"run_id": "r1", "tool": "search"}})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true})
	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_tool", Args: map[string]any{"run_id": "r1", "tool": "書く"}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, "SELECT tools FROM runs WHERE id=?", "r1"),
		map[string]any{"tools": `["search","書く"]`})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_tool", Args: map[string]any{"run_id": "missing", "tool": "x"}})
	rpcMustOK(t, res, err)

	badArgs := map[string]map[string]any{
		"missing-run":    {"tool": "x"},
		"empty-run":      {"run_id": "", "tool": "x"},
		"nonstring-run":  {"run_id": 1, "tool": "x"},
		"missing-tool":   {"run_id": "r1"},
		"empty-tool":     {"run_id": "r1", "tool": ""},
		"nonstring-tool": {"run_id": "r1", "tool": 1},
	}
	for name, args := range badArgs {
		t.Run(name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "add_tool", Args: args})
			rpcMustFail(t, res, err, "invalid ")
			if spy.calls != 0 {
				t.Fatalf("invalid args touched Store %d times", spy.calls)
			}
		})
	}
}

func TestRPCAddUsage(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)
	if err := store.StartRun("r1", "message", map[string]any{"kind": "dm"}, nil); err != nil {
		t.Fatal(err)
	}
	month := rpcTestNow.Local().Format("2006-01")
	res, err := core.CallRPC(ctx, RPCRequest{Op: "add_usage", Args: map[string]any{
		"run_id": "r1", "space": "", "requester": "", "in_tokens": 10, "out_tokens": 5,
	}})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true})
	sameJSON(t, rpcOneRow(t, store, "SELECT tokens_in, tokens_out FROM runs WHERE id=?", "r1"),
		map[string]any{"tokens_in": 10, "tokens_out": 5})
	sameJSON(t, rpcOneRow(t, store, `SELECT tokens_in, tokens_out FROM usage_month
 WHERE month=? AND space=? AND requester=?`, month, "-", "-"), map[string]any{"tokens_in": 10, "tokens_out": 5})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_usage", Args: map[string]any{
		"run_id": "r1", "space": "C1", "requester": "U1", "in_tokens": 3, "out_tokens": 2,
	}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, "SELECT tokens_in, tokens_out FROM runs WHERE id=?", "r1"),
		map[string]any{"tokens_in": 13, "tokens_out": 7})
	sameJSON(t, rpcOneRow(t, store, `SELECT tokens_in, tokens_out FROM usage_month
 WHERE month=? AND space=? AND requester=?`, month, "C1", "U1"), map[string]any{"tokens_in": 3, "tokens_out": 2})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_usage", Args: map[string]any{
		"run_id": "r1", "space": "C1", "requester": "U1", "in_tokens": 0, "out_tokens": 0,
	}})
	rpcMustOK(t, res, err)

	// Empty or omitted run_id skips the runs update but still increments usage_month,
	// matching Python Store.add_usage.
	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_usage", Args: map[string]any{
		"run_id": "", "space": "C2", "requester": "U2", "in_tokens": 4, "out_tokens": 6,
	}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT tokens_in, tokens_out FROM usage_month
 WHERE month=? AND space=? AND requester=?`, month, "C2", "U2"),
		map[string]any{"tokens_in": 4, "tokens_out": 6})

	res, err = core.CallRPC(ctx, RPCRequest{Op: "add_usage", Args: map[string]any{
		"space": "C3", "requester": "U3", "in_tokens": 7, "out_tokens": 8,
	}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT tokens_in, tokens_out FROM usage_month
 WHERE month=? AND space=? AND requester=?`, month, "C3", "U3"),
		map[string]any{"tokens_in": 7, "tokens_out": 8})
	sameJSON(t, rpcOneRow(t, store, "SELECT tokens_in, tokens_out FROM runs WHERE id=?", "r1"),
		map[string]any{"tokens_in": 13, "tokens_out": 7})

	badArgs := map[string]map[string]any{
		"nonstring-run":   {"run_id": 1, "space": "", "requester": "", "in_tokens": 0, "out_tokens": 0},
		"missing-space":   {"run_id": "r1", "requester": "", "in_tokens": 0, "out_tokens": 0},
		"nonstring-space": {"run_id": "r1", "space": 1, "requester": "", "in_tokens": 0, "out_tokens": 0},
		"missing-req":     {"run_id": "r1", "space": "", "in_tokens": 0, "out_tokens": 0},
		"nonstring-req":   {"run_id": "r1", "space": "", "requester": 1, "in_tokens": 0, "out_tokens": 0},
		"missing-in":      {"run_id": "r1", "space": "", "requester": "", "out_tokens": 0},
		"string-in":       {"run_id": "r1", "space": "", "requester": "", "in_tokens": "1", "out_tokens": 0},
		"float-in":        {"run_id": "r1", "space": "", "requester": "", "in_tokens": 1.5, "out_tokens": 0},
		"negative-in":     {"run_id": "r1", "space": "", "requester": "", "in_tokens": -1, "out_tokens": 0},
		"bool-in":         {"run_id": "r1", "space": "", "requester": "", "in_tokens": true, "out_tokens": 0},
		"missing-out":     {"run_id": "r1", "space": "", "requester": "", "in_tokens": 0},
		"string-out":      {"run_id": "r1", "space": "", "requester": "", "in_tokens": 0, "out_tokens": "1"},
		"negative-out":    {"run_id": "r1", "space": "", "requester": "", "in_tokens": 0, "out_tokens": -1},
	}
	for name, args := range badArgs {
		t.Run(name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "add_usage", Args: args})
			rpcMustFail(t, res, err, "invalid ")
			if spy.calls != 0 {
				t.Fatalf("invalid args touched Store %d times", spy.calls)
			}
		})
	}
}

func TestRPCReaction(t *testing.T) {
	ctx := context.Background()
	core, store := rpcTestCore(t)
	args := map[string]any{
		"channel": "C1", "ts": "111.111", "user_id": "U9", "reaction": "+1", "added": true,
	}
	res, err := core.CallRPC(ctx, RPCRequest{Op: "record_reaction", Args: args})
	rpcMustOK(t, res, err)
	sameJSON(t, res, map[string]any{"ok": true})
	if !rpcNoRow(t, store, "SELECT 1 FROM reactions") {
		t.Fatal("unwatched reaction was recorded")
	}

	channel, ts := "C1", "111.111"
	if err := store.RecordPost(channel, str(ts), nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	res, err = core.CallRPC(ctx, RPCRequest{Op: "record_reaction", Args: args})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT channel, ts, user, reaction, added, at FROM reactions`),
		map[string]any{"channel": "C1", "ts": "111.111", "user": "U9", "reaction": "+1", "added": 1, "at": 1794178409.125})

	if _, err := store.X(ctx, `INSERT INTO patrols(space,job_id,every_minutes,watermark,created_by,created_at)
VALUES(?,?,?,?,?,?)`, "C2", "p1", 5, "0", "U1", 1794178409.125); err != nil {
		t.Fatal(err)
	}
	res, err = core.CallRPC(ctx, RPCRequest{Op: "record_reaction", Args: map[string]any{
		"channel": "C2", "ts": "999.999", "user_id": "", "reaction": "eyes", "added": false,
	}})
	rpcMustOK(t, res, err)
	sameJSON(t, rpcOneRow(t, store, `SELECT user, reaction, added FROM reactions WHERE channel=? AND ts=?`, "C2", "999.999"),
		map[string]any{"user": "", "reaction": "eyes", "added": 0})

	badArgs := map[string]map[string]any{
		"missing-channel":    {"ts": "1", "user_id": "U", "reaction": "+1", "added": true},
		"empty-channel":      {"channel": "", "ts": "1", "user_id": "U", "reaction": "+1", "added": true},
		"nonstring-channel":  {"channel": 1, "ts": "1", "user_id": "U", "reaction": "+1", "added": true},
		"missing-ts":         {"channel": "C1", "user_id": "U", "reaction": "+1", "added": true},
		"empty-ts":           {"channel": "C1", "ts": "", "user_id": "U", "reaction": "+1", "added": true},
		"nonstring-ts":       {"channel": "C1", "ts": 1, "user_id": "U", "reaction": "+1", "added": true},
		"missing-user":       {"channel": "C1", "ts": "1", "reaction": "+1", "added": true},
		"nonstring-user":     {"channel": "C1", "ts": "1", "user_id": 1, "reaction": "+1", "added": true},
		"missing-reaction":   {"channel": "C1", "ts": "1", "user_id": "U", "added": true},
		"empty-reaction":     {"channel": "C1", "ts": "1", "user_id": "U", "reaction": "", "added": true},
		"nonstring-reaction": {"channel": "C1", "ts": "1", "user_id": "U", "reaction": 1, "added": true},
		"missing-added":      {"channel": "C1", "ts": "1", "user_id": "U", "reaction": "+1"},
		"string-added":       {"channel": "C1", "ts": "1", "user_id": "U", "reaction": "+1", "added": "true"},
		"number-added":       {"channel": "C1", "ts": "1", "user_id": "U", "reaction": "+1", "added": 1},
	}
	for name, bad := range badArgs {
		t.Run(name, func(t *testing.T) {
			spy := &rpcSpyStore{}
			res, err := (&Core{Store: spy}).CallRPC(ctx, RPCRequest{Op: "record_reaction", Args: bad})
			rpcMustFail(t, res, err, "invalid ")
			if spy.calls != 0 {
				t.Fatalf("invalid args touched Store %d times", spy.calls)
			}
		})
	}
}

func rpcFakeJev(endpoint string, logs *[]string) *JevClient {
	return &JevClient{
		Check:   Client{Endpoint: endpoint + jevPath, APIKey: "test-only-placeholder"}.Check,
		Domains: []string{"hlab.college"},
		Nonce:   func() string { return "rpc-nonce" },
		Warnf:   func(format string, _ ...any) { *logs = append(*logs, format) },
	}
}

const rpcJevLow = `{"answers":{"external_share":{"type":"noul","noul":0.01},"permanent_delete":{"type":"noul","noul":0.01}}}`
const rpcJevShare = `{"answers":{"external_share":{"type":"noul","noul":0.9},"permanent_delete":{"type":"noul","noul":0.1}}}`
const rpcJevDelete = `{"answers":{"external_share":{"type":"noul","noul":0.1},"permanent_delete":{"type":"noul","noul":0.9}}}`

func TestRPCJevCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("allow", func(t *testing.T) {
		server, cap := newJevServer(t, rpcJevLow)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "terminal", "tool_args": map[string]any{"command": "gws drive files list"},
			"settings": map[string]any{ExternalShare: "承認", ShareWithoutApproval: "Friend@Example.org", FullDelete: "承認"},
		}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "action": "allow"})
		if !cap.called || cap.method != http.MethodPost || cap.url != jevPath {
			t.Fatalf("Jev request not sent as expected: %+v", cap)
		}
		if !strings.Contains(string(cap.body), `"friend@example.org"`) {
			t.Errorf("allowlist was not lowercased and sent: %s", cap.body)
		}
		if len(logs) != 0 {
			t.Errorf("unexpected logs: %v", logs)
		}
	})

	t.Run("approve-share", func(t *testing.T) {
		server, _ := newJevServer(t, rpcJevShare)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "terminal", "tool_args": map[string]any{"command": "x"},
		}})
		rpcMustOK(t, res, err)
		if res["action"] != ActionApprove || !strings.Contains(res["message"].(string), "組織外への共有") {
			t.Fatalf("result = %v, want share approval", res)
		}
		ruleKey, _ := res["rule_key"].(string)
		if !strings.HasPrefix(ruleKey, "parataro:google-external-share:") || !strings.HasSuffix(ruleKey, ":rpc-nonce") {
			t.Fatalf("rule_key = %q", ruleKey)
		}
	})

	t.Run("block-share-forbidden", func(t *testing.T) {
		server, _ := newJevServer(t, rpcJevShare)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "terminal", "tool_args": map[string]any{"command": "x"},
			"settings": map[string]any{ExternalShare: "禁止"},
		}})
		rpcMustOK(t, res, err)
		if res["action"] != ActionBlock || !strings.Contains(res["message"].(string), "禁止") {
			t.Fatalf("result = %v, want share block", res)
		}
		if _, ok := res["rule_key"]; ok {
			t.Errorf("block should not include rule_key: %v", res)
		}
	})

	t.Run("delete-approve-and-block", func(t *testing.T) {
		server, _ := newJevServer(t, rpcJevDelete)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		for _, tc := range []struct {
			settings map[string]any
			action   string
		}{
			{nil, ActionApprove},
			{map[string]any{FullDelete: "禁止"}, ActionBlock},
		} {
			args := map[string]any{"tool": "terminal", "tool_args": map[string]any{"command": "x"}}
			if tc.settings != nil {
				args["settings"] = tc.settings
			}
			res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: args})
			rpcMustOK(t, res, err)
			if res["action"] != tc.action || !strings.Contains(res["message"].(string), "完全") {
				t.Fatalf("result = %v, want delete %s", res, tc.action)
			}
		}
	})

	t.Run("non-gate-tool-never-calls-jev", func(t *testing.T) {
		server, cap := newJevServer(t, rpcJevShare)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "read_file", "tool_args": map[string]any{"path": "/etc/hosts"},
		}})
		rpcMustOK(t, res, err)
		sameJSON(t, res, map[string]any{"ok": true, "action": "allow"})
		if cap.called {
			t.Fatal("Jev was called for a non-gate tool")
		}
	})

	t.Run("nil-jev-fails-safe-approve", func(t *testing.T) {
		core := &Core{}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "terminal", "tool_args": map[string]any{"command": "x"},
			"settings": map[string]any{ExternalShare: "そのまま"},
		}})
		rpcMustOK(t, res, err)
		if res["action"] != ActionApprove || !strings.Contains(res["message"].(string), "確認ができませんでした") {
			t.Fatalf("result = %v, want fail-safe approve", res)
		}
		if ruleKey, _ := res["rule_key"].(string); !strings.HasPrefix(ruleKey, "parataro:google-check-failed:") {
			t.Fatalf("rule_key = %q", ruleKey)
		}
	})

	t.Run("unconfigured-key-fails-safe-approve", func(t *testing.T) {
		t.Setenv("PARATARO_JEV_API_KEY", "")
		var logs []string
		core := &Core{Jev: &JevClient{
			Domains: []string{"hlab.college"},
			Nonce:   func() string { return "rpc-nonce" },
			Warnf:   func(format string, _ ...any) { logs = append(logs, format) },
		}}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "terminal", "tool_args": map[string]any{"command": "x"},
			"settings": map[string]any{ExternalShare: "そのまま"},
		}})
		rpcMustOK(t, res, err)
		if res["action"] != ActionApprove || !strings.Contains(res["message"].(string), "確認ができませんでした") {
			t.Fatalf("result = %v, want fail-safe approve", res)
		}
		if len(logs) != 1 || logs[0] != JevFailedLog {
			t.Errorf("logs = %v, want [%s]", logs, JevFailedLog)
		}
	})

	t.Run("http-error-fails-safe-approve", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: map[string]any{
			"tool": "write_file", "tool_args": map[string]any{"content": "x"},
			"settings": map[string]any{ExternalShare: "そのまま"},
		}})
		rpcMustOK(t, res, err)
		if res["action"] != ActionApprove || !strings.Contains(res["message"].(string), "確認ができませんでした") {
			t.Fatalf("result = %v, want fail-safe approve", res)
		}
		if ruleKey, _ := res["rule_key"].(string); !strings.HasPrefix(ruleKey, "parataro:google-check-failed:") {
			t.Fatalf("rule_key = %q", ruleKey)
		}
		if len(logs) != 1 || logs[0] != JevFailedLog {
			t.Errorf("logs = %v, want [%s]", logs, JevFailedLog)
		}
	})

	t.Run("malformed-args-never-call-http", func(t *testing.T) {
		server, cap := newJevServer(t, rpcJevLow)
		var logs []string
		core := &Core{Jev: rpcFakeJev(server.URL, &logs)}
		badArgs := map[string]map[string]any{
			"missing-tool":       {},
			"empty-tool":         {"tool": ""},
			"nonstring-tool":     {"tool": 1},
			"nonstring-toolargs": {"tool": "terminal", "tool_args": "x"},
			"list-toolargs":      {"tool": "terminal", "tool_args": []any{1}},
			"number-toolargs":    {"tool": "terminal", "tool_args": 5},
			"nonstring-settings": {"tool": "terminal", "settings": "x"},
			"nonstring-setting-value": {"tool": "terminal", "settings": map[string]any{
				ExternalShare: 5,
			}},
		}
		for name, args := range badArgs {
			t.Run(name, func(t *testing.T) {
				res, err := core.CallRPC(ctx, RPCRequest{Op: "jev_check", Args: args})
				rpcMustFail(t, res, err, "invalid ")
				if cap.called {
					t.Fatal("malformed args reached Jev")
				}
			})
		}
	})
}
