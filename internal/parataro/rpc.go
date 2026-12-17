package parataro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrUnsupportedRPCOp is returned for internal RPC op names parataro-core
// does not implement. The HTTP layer maps it to 400.
var ErrUnsupportedRPCOp = errors.New("unsupported rpc op")

// JevClient is the Google-gate dependency used by jev_check. Its zero value is
// the same Gate{}.Decide used by the plugin: it reads the environment and asks
// Jev through the real HTTP client. A nil Core.Jev always fails closed.
type JevClient = Gate

// RPCRequest is one internal RPC invocation over the daemon's Unix socket.
type RPCRequest struct {
	Op      string         `json:"op"`
	Args    map[string]any `json:"args"`
	Context *CallContext   `json:"context"`
}

// CallRPC dispatches one internal RPC op. Expected domain denials and argument
// errors come back as {"ok":false,"error":"..."} with no Go error, mirroring
// CallTool; only unknown ops and unexpected failures are Go errors.
func (c *Core) CallRPC(ctx context.Context, req RPCRequest) (map[string]any, error) {
	var (
		data map[string]any
		err  error
	)
	switch req.Op {
	case "patrol_get":
		data, err = c.rpcPatrolGet(ctx, req.Context)
	case "patrol_delete":
		data, err = c.rpcPatrolDelete(ctx, req.Context)
	case "patrol_upsert":
		data, err = c.rpcPatrolUpsert(ctx, req.Args, req.Context)
	case "timer_insert":
		data, err = c.rpcTimerInsert(ctx, req.Args, req.Context)
	case "timer_check_cancel":
		data, err = c.rpcTimerCheckCancel(ctx, req.Args, req.Context)
	case "timer_delete":
		data, err = c.rpcTimerDelete(ctx, req.Args, req.Context)
	case "add_tool":
		data, err = c.rpcAddTool(req.Args)
	case "add_usage":
		data, err = c.rpcAddUsage(req.Args)
	case "record_reaction":
		data, err = c.rpcRecordReaction(ctx, req.Args)
	case "jev_check":
		data, err = c.rpcJevCheck(req.Args)
	case "resolve_run":
		data, err = c.rpcResolveRun(ctx, req.Args)
	case "begin_run":
		data, err = c.rpcBeginRun(ctx, req.Args)
	case "record_replies":
		data, err = c.rpcRecordReplies(ctx, req.Args)
	default:
		return nil, ErrUnsupportedRPCOp
	}
	if err != nil {
		var tf toolFailure
		if errors.As(err, &tf) {
			return map[string]any{"ok": false, "error": tf.Error()}, nil
		}
		return nil, err
	}
	if data == nil {
		data = map[string]any{}
	}
	data["ok"] = true
	return data, nil
}

func rpcContext(cc *CallContext) (*CallContext, error) {
	if cc == nil {
		return nil, toolFailure(contextMissingError)
	}
	return cc, nil
}

func rpcRequirePatrolContext(cc *CallContext) (*CallContext, error) {
	cc, err := rpcContext(cc)
	if err != nil {
		return nil, err
	}
	if !cc.CanPostToSpace || !truthyStr(cc.Space) {
		return nil, toolFailure("見回りは Space の中でだけ設定できます")
	}
	return cc, nil
}

func rpcContextRequester(cc *CallContext) string {
	if cc == nil || cc.Requester == nil {
		return ""
	}
	return *cc.Requester
}

func rpcContextSpace(cc *CallContext) string {
	if cc == nil || cc.Space == nil {
		return ""
	}
	return *cc.Space
}

func rpcContextThreadTS(cc *CallContext) string {
	if cc == nil || cc.ThreadTS == nil {
		return ""
	}
	return *cc.ThreadTS
}

func (c *Core) rpcStore() (Store, error) {
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	return c.Store, nil
}

func rpcArgsMap(args map[string]any) map[string]any {
	if args == nil {
		return map[string]any{}
	}
	return args
}

func rpcString(args map[string]any, key string) (string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", toolFailure(fmt.Sprintf("invalid %s: must be a string", key))
	}
	s, ok := raw.(string)
	if !ok {
		return "", toolFailure(fmt.Sprintf("invalid %s: must be a string", key))
	}
	return s, nil
}

func rpcNonEmptyString(args map[string]any, key string) (string, error) {
	s, err := rpcString(args, key)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", toolFailure(fmt.Sprintf("invalid %s: must be a non-empty string", key))
	}
	return s, nil
}

func rpcOptionalString(args map[string]any, key string) (string, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, toolFailure(fmt.Sprintf("invalid %s: must be a string", key))
	}
	return s, true, nil
}

func rpcInt(args map[string]any, key string, min int64) (int64, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, toolFailure(fmt.Sprintf("invalid %s: must be an integer", key))
	}
	var v int64
	switch t := raw.(type) {
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0, toolFailure(fmt.Sprintf("invalid %s: must be an integer", key))
		}
		v = n
	case int:
		v = int64(t)
	case int64:
		v = t
	default:
		return 0, toolFailure(fmt.Sprintf("invalid %s: must be an integer", key))
	}
	if v < min {
		return 0, toolFailure(fmt.Sprintf("invalid %s: must be >= %d", key, min))
	}
	return v, nil
}

func rpcBool(args map[string]any, key string) (bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return false, toolFailure(fmt.Sprintf("invalid %s: must be a boolean", key))
	}
	b, ok := raw.(bool)
	if !ok {
		return false, toolFailure(fmt.Sprintf("invalid %s: must be a boolean", key))
	}
	return b, nil
}

func rpcSettings(args map[string]any) (map[string]string, error) {
	raw, ok := args["settings"]
	if !ok || raw == nil {
		return nil, nil
	}
	out := map[string]string{}
	switch t := raw.(type) {
	case map[string]string:
		for k, v := range t {
			out[k] = v
		}
	case map[string]any:
		for k, v := range t {
			s, ok := v.(string)
			if !ok {
				return nil, toolFailure("invalid settings: values must be strings")
			}
			out[k] = s
		}
	default:
		return nil, toolFailure("invalid settings: must be an object")
	}
	return out, nil
}

func rpcToolArgs(args map[string]any) (any, error) {
	raw, ok := args["tool_args"]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	switch t := raw.(type) {
	case map[string]any:
		return t, nil
	case map[string]string:
		out := make(map[string]any, len(t))
		for k, v := range t {
			out[k] = v
		}
		return out, nil
	default:
		return nil, toolFailure("invalid tool_args: must be an object")
	}
}

func (c *Core) rpcPatrolGet(ctx context.Context, cc *CallContext) (map[string]any, error) {
	cc, err := rpcRequirePatrolContext(cc)
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	row, err := store.One(ctx, "SELECT job_id FROM patrols WHERE space=?", rpcContextSpace(cc))
	if err != nil {
		return nil, err
	}
	if row == nil {
		return map[string]any{"job_id": nil, "found": false}, nil
	}
	jobID, ok := row["job_id"].(string)
	if !ok {
		return nil, errors.New("patrol job_id is not text")
	}
	return map[string]any{"job_id": jobID, "found": true}, nil
}

func (c *Core) rpcPatrolDelete(ctx context.Context, cc *CallContext) (map[string]any, error) {
	cc, err := rpcRequirePatrolContext(cc)
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	if _, err := store.X(ctx, "DELETE FROM patrols WHERE space=?", rpcContextSpace(cc)); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (c *Core) rpcPatrolUpsert(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	cc, err := rpcRequirePatrolContext(cc)
	if err != nil {
		return nil, err
	}
	args = rpcArgsMap(args)
	jobID, err := rpcNonEmptyString(args, "job_id")
	if err != nil {
		return nil, err
	}
	every, err := rpcInt(args, "every_minutes", 1)
	if err != nil {
		return nil, err
	}
	watermark, hasWatermark, err := rpcOptionalString(args, "watermark")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	now := c.nowSeconds()
	if !hasWatermark || watermark == "" {
		watermark = strconv.FormatFloat(now, 'f', 6, 64)
	}
	_, err = store.X(ctx, `INSERT OR REPLACE INTO patrols(space,job_id,every_minutes,watermark,created_by,created_at)
VALUES(?,?,?,?,?,?)`, rpcContextSpace(cc), jobID, every, watermark, cc.Requester, now)
	if err != nil {
		return nil, err
	}
	return map[string]any{"job_id": jobID, "every_minutes": every}, nil
}

func (c *Core) rpcTimerInsert(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	cc, err := rpcContext(cc)
	if err != nil {
		return nil, err
	}
	args = rpcArgsMap(args)
	jobID, err := rpcNonEmptyString(args, "job_id")
	if err != nil {
		return nil, err
	}
	task, err := rpcNonNullStringTrimmed(args, "task", "task が空です")
	if err != nil {
		return nil, err
	}
	threadArg, hasThreadArg, err := rpcOptionalString(args, "thread_ts")
	if err != nil {
		return nil, err
	}
	space := ""
	if cc.CanPostToSpace {
		space = rpcContextSpace(cc)
	}
	requester := rpcContextRequester(cc)
	if space == "" && requester == "" {
		return nil, toolFailure("宛先がありません")
	}
	threadTS := threadArg
	if !hasThreadArg || threadTS == "" {
		threadTS = rpcContextThreadTS(cc)
	}
	var spaceValue any
	if space != "" {
		spaceValue = space
	}
	var requesterValue any
	if requester != "" {
		requesterValue = requester
	}
	var threadValue any
	if threadTS != "" {
		threadValue = threadTS
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	now := c.nowSeconds()
	_, err = store.X(ctx, `INSERT INTO timers(job_id,space,thread_ts,requester,task,due_at,created_at)
VALUES(?,?,?,?,?,?,?)`, jobID, spaceValue, threadValue, requesterValue, task, now, now)
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func rpcNonNullStringTrimmed(args map[string]any, key, emptyMsg string) (string, error) {
	s, err := rpcString(args, key)
	if err != nil {
		return "", err
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", toolFailure(emptyMsg)
	}
	return s, nil
}

func (c *Core) rpcTimerOwnership(ctx context.Context, store Store, cc *CallContext, jobID string) (bool, bool, error) {
	row, err := store.One(ctx, "SELECT requester, space FROM timers WHERE job_id=?", jobID)
	if err != nil || row == nil {
		return false, false, err
	}
	requesterMatch := rpcRequesterMatches(row["requester"], cc.Requester)
	rowSpace, _ := row["space"].(string)
	spaceMatch := cc.CanPostToSpace && rowSpace != "" && cc.Space != nil && rowSpace == *cc.Space
	return true, requesterMatch || spaceMatch, nil
}

func rpcRequesterMatches(rowValue any, requester *string) bool {
	want := ""
	hasWant := requester != nil && *requester != ""
	if hasWant {
		want = *requester
	}
	if rowValue == nil {
		return !hasWant
	}
	s, ok := rowValue.(string)
	if !ok {
		return false
	}
	return hasWant && s == want
}

func (c *Core) rpcTimerCheckCancel(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	cc, err := rpcContext(cc)
	if err != nil {
		return nil, err
	}
	jobID, err := rpcNonEmptyString(rpcArgsMap(args), "job_id")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	found, allowed, err := c.rpcTimerOwnership(ctx, store, cc, jobID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"allowed": allowed, "found": found}, nil
}

func (c *Core) rpcTimerDelete(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	cc, err := rpcContext(cc)
	if err != nil {
		return nil, err
	}
	jobID, err := rpcNonEmptyString(rpcArgsMap(args), "job_id")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	found, allowed, err := c.rpcTimerOwnership(ctx, store, cc, jobID)
	if err != nil {
		return nil, err
	}
	if !found || !allowed {
		return map[string]any{"deleted": false}, nil
	}
	if _, err := store.X(ctx, "DELETE FROM timers WHERE job_id=?", jobID); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": true}, nil
}

func (c *Core) rpcAddTool(args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	runID, err := rpcNonEmptyString(args, "run_id")
	if err != nil {
		return nil, err
	}
	tool, err := rpcNonEmptyString(args, "tool")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	if err := store.AddTool(runID, tool); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (c *Core) rpcAddUsage(args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	runID, hasRunID, err := rpcOptionalString(args, "run_id")
	if err != nil {
		return nil, err
	}
	space, err := rpcString(args, "space")
	if err != nil {
		return nil, err
	}
	requester, err := rpcString(args, "requester")
	if err != nil {
		return nil, err
	}
	inTokens, err := rpcInt(args, "in_tokens", 0)
	if err != nil {
		return nil, err
	}
	outTokens, err := rpcInt(args, "out_tokens", 0)
	if err != nil {
		return nil, err
	}
	if space == "" {
		space = "-"
	}
	if requester == "" {
		requester = "-"
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	var runIDValue *string
	if hasRunID && runID != "" {
		runIDValue = &runID
	}
	if err := store.AddUsage(runIDValue, space, requester, inTokens, outTokens); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (c *Core) rpcRecordReaction(ctx context.Context, args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	channel, err := rpcNonEmptyString(args, "channel")
	if err != nil {
		return nil, err
	}
	ts, err := rpcNonEmptyString(args, "ts")
	if err != nil {
		return nil, err
	}
	userID, err := rpcString(args, "user_id")
	if err != nil {
		return nil, err
	}
	reaction, err := rpcNonEmptyString(args, "reaction")
	if err != nil {
		return nil, err
	}
	added, err := rpcBool(args, "added")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	watched, err := store.One(ctx, `SELECT 1 FROM posts WHERE channel=? AND ts=?
UNION SELECT 1 FROM patrols WHERE space=?`, channel, ts, channel)
	if err != nil {
		return nil, err
	}
	if watched == nil {
		return map[string]any{}, nil
	}
	if err := store.RecordReaction(channel, ts, userID, reaction, added); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (c *Core) rpcJevCheck(args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	tool, err := rpcNonEmptyString(args, "tool")
	if err != nil {
		return nil, err
	}
	toolArgs, err := rpcToolArgs(args)
	if err != nil {
		return nil, err
	}
	settings, err := rpcSettings(args)
	if err != nil {
		return nil, err
	}
	gate := Gate{}
	if c.Jev != nil {
		gate = *c.Jev
	} else {
		gate.Check = func(string, any, []string, []string) ([2]float64, error) {
			return [2]float64{}, errors.New("Jev is not configured")
		}
	}
	decision := gate.Decide(tool, toolArgs, settings)
	if decision == nil {
		return map[string]any{"action": "allow"}, nil
	}
	out := map[string]any{"action": decision.Action, "message": decision.Message}
	if decision.RuleKey != "" {
		out["rule_key"] = decision.RuleKey
	}
	return out, nil
}
