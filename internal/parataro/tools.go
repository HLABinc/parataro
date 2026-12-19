package parataro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrUnsupportedTool is returned for tool names this daemon does not expose
// yet. Scheduled (cron) tools stay in Python until a later phase.
var ErrUnsupportedTool = errors.New("unsupported tool")

const (
	contextMissingError = "この実行のコンテキストが確定していません"
	noSpaceError        = "この実行で読める Space がありません"
	noEmailError        = "メールアドレスを取得できませんでした"
)

// CallContext is the explicit per-call Hermes state the shim passes with each
// request. The daemon has no Hermes session state, so a missing or empty
// session_id is denied instead of falling back to anything.
type CallContext struct {
	SessionID           string   `json:"session_id"`
	Kind                string   `json:"kind"`
	Requester           *string  `json:"requester"`
	Space               *string  `json:"space"`
	ChatID              *string  `json:"chat_id"`
	ThreadTS            *string  `json:"thread_ts"`
	Viewing             *string  `json:"viewing"`
	PersonalCanvasOwner *string  `json:"personal_canvas_owner"`
	SpaceCanvasOf       *string  `json:"space_canvas_of"`
	CanPostToSpace      bool     `json:"can_post_to_space"`
	ReadableCanvasIDs   []string `json:"readable_canvas_ids"`
	RunID               string   `json:"run_id"`
	Trigger             string   `json:"trigger"`
}

// ToolRequest is one tool invocation over the daemon's HTTP/Unix transport.
type ToolRequest struct {
	Tool    string         `json:"tool"`
	Args    map[string]any `json:"args"`
	Context *CallContext   `json:"context"`
}

type toolFailure string

func (e toolFailure) Error() string { return string(e) }

type canvasCacheEntry struct {
	updated float64
	content string
}

// Core runs the parataro tools on top of the phase 1 Slack/Store code. Only
// metadata and Canvas bodies are cached in memory, never in the database.
// TemplatesDir holds personal-template.md/default-coc.md ("" means no
// templates); StoppedPath is the stop marker ("" uses $HERMES_HOME/parataro.stopped);
// Files configures attachment fetches (nil derives Home from $HERMES_HOME).
type Core struct {
	Slack           *SlackClient
	Store           Store
	Now             func() time.Time
	TemplatesDir    string
	StoppedPath     string
	Files           *Files
	Jev             *JevClient
	Lake            *LakeResolver
	OpsChannel      string
	MonthlyTokenCap int64

	mu          sync.Mutex
	canvasCache map[string]canvasCacheEntry
	canvasLocks map[string]*sync.Mutex
	botUser     *string

	uploadPollAttempts int
	uploadPollInterval time.Duration
}

// CallTool dispatches one tool. Tool-level denials, Slack API errors and
// Japanese error results come back as the same {"ok":false,"error":...}
// object Python's _safe wrapper returns; only unexpected errors are returned as
// Go errors.
func (c *Core) CallTool(ctx context.Context, req ToolRequest) (map[string]any, error) {
	var (
		data map[string]any
		err  error
	)
	switch req.Tool {
	case "parataro_canvas_read":
		data, err = c.canvasRead(ctx, req.Args, req.Context)
	case "parataro_delivery_prefs":
		data, err = c.deliveryPrefs(ctx, req.Args, req.Context)
	case "parataro_thread_read":
		data, err = c.threadRead(ctx, req.Args, req.Context)
	case "parataro_timer_list":
		data, err = c.timerList(ctx, req.Args, req.Context)
	case "parataro_user_email":
		data, err = c.userEmail(ctx, req.Args, req.Context)
	case "parataro_my_records":
		data, err = c.myRecords(ctx, req.Args, req.Context)
	case "parataro_canvas_create":
		data, err = c.canvasCreate(ctx, req.Args, req.Context)
	case "parataro_canvas_write":
		data, err = c.canvasWrite(ctx, req.Args, req.Context)
	case "parataro_post":
		data, err = c.post(ctx, req.Args, req.Context)
	case "parataro_post_edit":
		data, err = c.postEdit(ctx, req.Args, req.Context)
	case "parataro_post_delete":
		data, err = c.postDelete(ctx, req.Args, req.Context)
	case "parataro_react":
		data, err = c.react(ctx, req.Args, req.Context)
	case "parataro_note":
		data, err = c.note(ctx, req.Args, req.Context)
	case "parataro_file_fetch":
		data, err = c.fileFetch(ctx, req.Args, req.Context)
	default:
		return nil, ErrUnsupportedTool
	}
	if err != nil {
		var se *SlackError
		if errors.As(err, &se) {
			return map[string]any{"ok": false, "error": "Slack: " + se.Code}, nil
		}
		var tf toolFailure
		if errors.As(err, &tf) {
			return map[string]any{"ok": false, "error": tf.Error()}, nil
		}
		return nil, err
	}
	data["ok"] = true
	return data, nil
}

func requireContext(cc *CallContext) (RunContext, error) {
	if cc == nil || cc.SessionID == "" {
		return RunContext{}, toolFailure(contextMissingError)
	}
	ids := make(map[string]bool, len(cc.ReadableCanvasIDs))
	for _, id := range cc.ReadableCanvasIDs {
		ids[id] = true
	}
	return RunContext{
		Kind: cc.Kind, Requester: cc.Requester, Space: cc.Space, ChatID: cc.ChatID,
		ThreadTS: cc.ThreadTS, Viewing: cc.Viewing, PersonalCanvasOwner: cc.PersonalCanvasOwner,
		SpaceCanvasOf: cc.SpaceCanvasOf, CanPostToSpace: cc.CanPostToSpace,
		ReadableCanvasIDs: ids,
	}, nil
}

func (c *Core) nowTime() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Core) nowSeconds() float64 {
	now := c.nowTime()
	return float64(now.Unix()) + float64(now.Nanosecond())/1e9
}

func argString(args map[string]any, key string) (string, error) {
	value := args[key]
	if value == nil {
		return "", nil
	}
	s, ok := value.(string)
	if !ok {
		return "", toolFailure(fmt.Sprintf("invalid %s: must be a string", key))
	}
	return s, nil
}

var errNotInteger = errors.New("not an integer")

type parsedInt struct {
	present  bool
	value    int64
	overflow int // -1 below int64 min, 1 above int64 max, 0 in range
}

func parseIntArg(args map[string]any, key string) (parsedInt, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return parsedInt{}, nil
	}
	var (
		v   int64
		ov  int
		err error
	)
	switch t := raw.(type) {
	case string:
		v, ov, err = parseStringInteger(t)
	case json.Number:
		v, ov, err = parseDecimalInteger(string(t))
	case int:
		v = int64(t)
	case int64:
		v = t
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			err = errNotInteger
		} else {
			v, ov, err = parseDecimalInteger(strconv.FormatFloat(t, 'g', -1, 64))
		}
	case float32:
		if f := float64(t); math.IsNaN(f) || math.IsInf(f, 0) {
			err = errNotInteger
		} else {
			v, ov, err = parseDecimalInteger(strconv.FormatFloat(f, 'g', -1, 32))
		}
	default:
		err = errNotInteger
	}
	if err != nil {
		return parsedInt{}, toolFailure(fmt.Sprintf("invalid %s: must be an integer", key))
	}
	return parsedInt{present: true, value: v, overflow: ov}, nil
}

// parseStringInteger accepts what Python int() accepts for decimal strings
// here: surrounding whitespace, an optional sign, and ASCII digits.
func parseStringInteger(s string) (int64, int, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, 0, errNotInteger
	}
	i := 0
	if t[0] == '+' || t[0] == '-' {
		i = 1
	}
	if i == len(t) {
		return 0, 0, errNotInteger
	}
	for j := i; j < len(t); j++ {
		if t[j] < '0' || t[j] > '9' {
			return 0, 0, errNotInteger
		}
	}
	return parseDecimalInteger(t)
}

// parseDecimalInteger truncates a JSON number toward zero without converting
// through float64 (which can overflow to MinInt64 on amd64). Values outside
// int64 saturate and report the direction.
func parseDecimalInteger(s string) (int64, int, error) {
	if s == "" {
		return 0, 0, errNotInteger
	}
	i := 0
	neg := false
	if s[i] == '+' || s[i] == '-' {
		neg = s[i] == '-'
		i++
	}
	intStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	intPart := s[intStart:i]
	fracStart, fracEnd := i, i
	if i < len(s) && s[i] == '.' {
		i++
		fracStart = i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		fracEnd = i
	}
	if len(intPart) == 0 && fracEnd == fracStart {
		return 0, 0, errNotInteger
	}
	exp := 0
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		expNeg := false
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			expNeg = s[i] == '-'
			i++
		}
		ds := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if exp < 100000000 {
				exp = exp*10 + int(s[i]-'0')
			}
			i++
		}
		if i == ds {
			return 0, 0, errNotInteger
		}
		if expNeg {
			exp = -exp
		}
	}
	if i != len(s) {
		return 0, 0, errNotInteger
	}
	digits := strings.TrimLeft(intPart+s[fracStart:fracEnd], "0")
	if digits == "" {
		return 0, 0, nil
	}
	over := 1
	if neg {
		over = -1
	}
	scale := exp - (fracEnd - fracStart)
	if scale < 0 {
		drop := -scale
		if drop >= len(digits) {
			return 0, 0, nil
		}
		digits = digits[:len(digits)-drop]
	} else if scale > 0 {
		if len(digits)+scale > 19 {
			return 0, over, nil
		}
		digits += strings.Repeat("0", scale)
	}
	if len(digits) > 19 {
		return 0, over, nil
	}
	text := digits
	if neg {
		text = "-" + text
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, over, nil
	}
	return v, 0, nil
}

func argLimit(args map[string]any, def int) (int, error) {
	v, err := parseIntArg(args, "limit")
	if err != nil {
		return 0, err
	}
	if !v.present {
		return def, nil
	}
	switch {
	case v.overflow < 0 || (v.overflow == 0 && v.value < 1):
		return 1, nil
	case v.overflow > 0 || v.value > 100:
		return 100, nil
	default:
		return int(v.value), nil
	}
}

func argDays(args map[string]any, def int64) (int64, error) {
	v, err := parseIntArg(args, "days")
	if err != nil {
		return 0, err
	}
	if !v.present {
		return def, nil
	}
	if v.overflow != 0 {
		return 0, toolFailure("invalid days: integer out of range")
	}
	if v.value == 0 {
		return def, nil
	}
	return v.value, nil
}

func valueTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case float32:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return t != ""
		}
		return f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

func toFloat(v any) (float64, error) {
	switch t := v.(type) {
	case json.Number:
		return t.Float64()
	case float64:
		return t, nil
	case int:
		return float64(t), nil
	case int64:
		return float64(t), nil
	case string:
		return strconv.ParseFloat(t, 64)
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("not a number: %T", v)
}

func sharedCanvases() map[string]bool {
	out := map[string]bool{}
	for _, id := range strings.Split(os.Getenv("PARATARO_SHARED_CANVASES"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			out[id] = true
		}
	}
	return out
}

func deliveryHeading() string {
	if heading, ok := os.LookupEnv("PARATARO_DELIVERY_HEADING"); ok {
		return heading
	}
	return "届け方"
}

// readCanvas mirrors Python's _read_canvas: skip canvases.getContent when the
// file metadata's updated timestamp has not changed.
func (c *Core) readCanvas(ctx context.Context, canvasID string) (string, map[string]any, error) {
	meta, err := c.Slack.FileMeta(ctx, canvasID)
	if err != nil {
		return "", nil, err
	}
	updated, err := canvasUpdated(meta)
	if err != nil {
		return "", nil, err
	}
	c.mu.Lock()
	hit, ok := c.canvasCache[canvasID]
	c.mu.Unlock()
	var content string
	if ok && hit.updated == updated {
		content = hit.content
	} else {
		content, err = c.Slack.CanvasContent(ctx, canvasID)
		if err != nil {
			return "", nil, err
		}
		c.mu.Lock()
		if c.canvasCache == nil {
			c.canvasCache = map[string]canvasCacheEntry{}
		}
		c.canvasCache[canvasID] = canvasCacheEntry{updated: updated, content: content}
		c.mu.Unlock()
	}
	var updatedISO any
	if updated != 0 {
		updatedISO = *StoreISO(&updated)
	}
	return content, map[string]any{
		"id":        canvasID,
		"updated":   updatedISO,
		"chars":     utf8.RuneCountInString(content),
		"permalink": meta["permalink"],
	}, nil
}

func canvasUpdated(meta map[string]any) (float64, error) {
	value := meta["updated"]
	if !valueTruthy(value) {
		value = meta["timestamp"]
	}
	if !valueTruthy(value) {
		return 0, nil
	}
	return toFloat(value)
}

func (c *Core) canvasOf(ctx context.Context, owner *string) (*string, error) {
	if !truthyStr(owner) {
		return nil, nil
	}
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	r, err := c.Store.One(ctx, "SELECT canvas_id FROM canvases WHERE owner=?", *owner)
	if err != nil || r == nil {
		return nil, err
	}
	id, ok := r["canvas_id"].(string)
	if !ok {
		return nil, errors.New("canvas_id is not text")
	}
	return &id, nil
}

var userIDPattern = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

func (c *Core) canvasRead(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	cid, err := argString(args, "canvas_id")
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	if cid == "" || (!run.ReadableCanvasIDs[cid] && !sharedCanvases()[cid]) {
		return map[string]any{"found": false}, nil
	}
	body, meta, err := c.readCanvas(ctx, cid)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"found": true, "content": body}
	for k, v := range meta {
		out[k] = v
	}
	return out, nil
}

func (c *Core) deliveryPrefs(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	user, err := argString(args, "user_id")
	if err != nil {
		return nil, err
	}
	if _, err := requireContext(cc); err != nil {
		return nil, err
	}
	var cid *string
	if userIDPattern.MatchString(user) {
		var err error
		cid, err = c.canvasOf(ctx, &user)
		if err != nil {
			return nil, err
		}
	}
	if cid == nil {
		return map[string]any{"found": false}, nil
	}
	body, _, err := c.readCanvas(ctx, *cid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"found": true, "section": Section(body, deliveryHeading())}, nil
}

func (c *Core) dmChannel(ctx context.Context, run RunContext) (*string, error) {
	if !truthyStr(run.Requester) {
		return nil, nil
	}
	r, err := c.Slack.Call(ctx, "conversations.open", map[string]any{"users": *run.Requester}, SlackCallOptions{})
	if err != nil {
		return nil, err
	}
	channel, _ := r["channel"].(map[string]any)
	id, _ := channel["id"].(string)
	if id == "" {
		return nil, errors.New("Slack conversations.open response has no channel id")
	}
	return &id, nil
}

func (c *Core) threadRead(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	threadTS, err := argString(args, "thread_ts")
	if err != nil {
		return nil, err
	}
	days, err := argDays(args, 1)
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	var channel string
	if truthyStr(run.Space) {
		channel = *run.Space
	} else if truthyStr(run.SpaceCanvasOf) {
		channel = *run.SpaceCanvasOf
	}
	if channel == "" && run.Kind == DM {
		dm, err := c.dmChannel(ctx, run)
		if err != nil {
			return nil, err
		}
		if dm != nil {
			channel = *dm
		}
	}
	if channel == "" {
		return nil, toolFailure(noSpaceError)
	}
	var messages []map[string]any
	if threadTS != "" {
		messages, err = c.Slack.Replies(ctx, channel, threadTS, 0)
	} else {
		oldest := strconv.FormatFloat(c.nowSeconds()-86400*float64(days), 'f', -1, 64)
		messages, err = c.Slack.HistorySince(ctx, channel, oldest, 0)
	}
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		out = append(out, briefMessage(m))
	}
	return map[string]any{"channel": channel, "messages": out}, nil
}

func briefMessage(m map[string]any) map[string]any {
	out := map[string]any{"ts": m["ts"], "user": pythonOr(m["user"], m["bot_id"])}
	text, _ := m["text"].(string)
	runes := []rune(text)
	if len(runes) > 1500 {
		runes = runes[:1500]
	}
	out["text"] = string(runes)
	if valueTruthy(m["thread_ts"]) && !reflect.DeepEqual(m["thread_ts"], m["ts"]) {
		out["thread_ts"] = m["thread_ts"]
	}
	if truthy(m["reply_count"]) {
		out["reply_count"] = m["reply_count"]
	}
	if truthy(m["reactions"]) {
		reactions, _ := m["reactions"].([]any)
		list := make([]map[string]any, 0, len(reactions))
		for _, raw := range reactions {
			r, _ := raw.(map[string]any)
			list = append(list, map[string]any{"name": r["name"], "count": r["count"], "users": r["users"]})
		}
		out["reactions"] = list
	}
	if truthy(m["files"]) {
		files, _ := m["files"].([]any)
		list := make([]map[string]any, 0, len(files))
		for _, raw := range files {
			f, _ := raw.(map[string]any)
			list = append(list, map[string]any{
				"id": f["id"], "name": f["name"], "mimetype": f["mimetype"], "size": f["size"],
			})
		}
		out["files"] = list
	}
	return out
}

func pythonOr(a, b any) any {
	if valueTruthy(a) {
		return a
	}
	return b
}

func (c *Core) timerList(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	requester, space := "-", "-"
	if truthyStr(run.Requester) {
		requester = *run.Requester
	}
	if truthyStr(run.Space) {
		space = *run.Space
	}
	rows, err := c.Store.X(ctx, "SELECT job_id, space, thread_ts, task FROM timers WHERE requester=? OR (space IS NOT NULL AND space=?)",
		requester, space)
	if err != nil {
		return nil, err
	}
	timers := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		timers = append(timers, map[string]any(r))
	}
	return map[string]any{"timers": timers}, nil
}

func (c *Core) userEmail(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	userID, err := argString(args, "user_id")
	if err != nil {
		return nil, err
	}
	email, err := c.Slack.UserEmail(ctx, userID)
	if err != nil {
		return nil, err
	}
	if email == nil || *email == "" {
		return nil, toolFailure(noEmailError)
	}
	return map[string]any{"email": *email}, nil
}

func (c *Core) botUserID(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.botUser != nil {
		id := *c.botUser
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()
	r, err := c.Slack.Call(ctx, "auth.test", map[string]any{}, SlackCallOptions{})
	if err != nil {
		return "", err
	}
	id, ok := r["user_id"].(string)
	if !ok {
		return "", errors.New("Slack auth.test response has no user_id")
	}
	c.mu.Lock()
	c.botUser = &id
	c.mu.Unlock()
	return id, nil
}

func (c *Core) repliesAfter(ctx context.Context, post map[string]any) ([]map[string]any, error) {
	channel, _ := post["channel"].(string)
	root, _ := post["thread_ts"].(string)
	if root == "" {
		root, _ = post["ts"].(string)
	}
	messages, err := c.Slack.Replies(ctx, channel, root, 50)
	if err != nil {
		var se *SlackError
		if errors.As(err, &se) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	postTS, _ := post["ts"].(string)
	postTime, err := strconv.ParseFloat(postTS, 64)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, m := range messages {
		ts, _ := m["ts"].(string)
		at, err := strconv.ParseFloat(ts, 64)
		if err != nil {
			return nil, err
		}
		if !(at > postTime) {
			continue
		}
		bot, err := c.botUserID(ctx)
		if err != nil {
			return nil, err
		}
		if user, ok := m["user"].(string); ok && user == bot {
			continue
		}
		out = append(out, map[string]any{"ts": m["ts"], "user": m["user"]})
	}
	return out, nil
}

func toolClone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c *Core) myRecords(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	limit, err := argLimit(args, 20)
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	if !truthyStr(run.Requester) {
		return nil, toolFailure("依頼者のいない実行では使えません")
	}
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	me := *run.Requester
	runs, err := c.Store.X(ctx, `SELECT DISTINCT r.* FROM runs r LEFT JOIN posts p ON p.run_id=r.id
 WHERE r.requester=? OR p.recipient=? ORDER BY r.started_at DESC LIMIT ?`, me, me, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(runs))
	for _, r := range runs {
		postRows, err := c.Store.X(ctx, "SELECT channel, ts, thread_ts, recipient, proactive, deleted FROM posts WHERE run_id=?", r["id"])
		if err != nil {
			return nil, err
		}
		posts := make([]map[string]any, 0, len(postRows))
		for _, row := range postRows {
			p := toolClone(map[string]any(row))
			reactionRows, err := c.Store.X(ctx, "SELECT user, reaction, added FROM reactions WHERE channel=? AND ts=?", p["channel"], p["ts"])
			if err != nil {
				return nil, err
			}
			reactions := make([]map[string]any, 0, len(reactionRows))
			for _, rr := range reactionRows {
				reactions = append(reactions, toolClone(map[string]any(rr)))
			}
			p["reactions"] = reactions
			replies, err := c.repliesAfter(ctx, p)
			if err != nil {
				return nil, err
			}
			p["replies"] = replies
			posts = append(posts, p)
		}
		d := toolClone(map[string]any(r))
		started, err := toFloat(d["started_at"])
		if err != nil {
			return nil, err
		}
		d["started_at"] = *StoreISO(&started)
		d["posts"] = posts
		out = append(out, d)
	}
	canvas, err := c.canvasOf(ctx, &me)
	if err != nil {
		return nil, err
	}
	var personal any
	if canvas != nil {
		personal = *canvas
	}
	return map[string]any{"personal_canvas": personal, "runs": out}, nil
}
