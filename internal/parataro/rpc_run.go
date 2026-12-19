package parataro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
)

type runEnv struct {
	platform, chatID, chatType, actorID, userID, threadID string
}

func rpcRunEnvArg(raw any, present bool) (runEnv, error) {
	var env runEnv
	if !present || raw == nil {
		return env, nil
	}
	var m map[string]any
	switch t := raw.(type) {
	case map[string]any:
		m = t
	case map[string]string:
		m = make(map[string]any, len(t))
		for k, v := range t {
			m[k] = v
		}
	default:
		return env, toolFailure("invalid env: must be an object")
	}
	fields := []struct {
		key string
		dst *string
	}{
		{"platform", &env.platform},
		{"chat_id", &env.chatID},
		{"chat_type", &env.chatType},
		{"actor_id", &env.actorID},
		{"user_id", &env.userID},
		{"thread_id", &env.threadID},
	}
	for _, f := range fields {
		rawValue, ok := m[f.key]
		if !ok || rawValue == nil {
			continue
		}
		s, ok := rawValue.(string)
		if !ok {
			return env, toolFailure("invalid env." + f.key + ": must be a string")
		}
		*f.dst = s
	}
	return env, nil
}

func rpcNumberArg(raw any, name string) (float64, error) {
	var v float64
	switch t := raw.(type) {
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, toolFailure("invalid " + name + ": must be a number")
		}
		v = f
	case float64:
		v = t
	case float32:
		v = float64(t)
	case int:
		v = float64(t)
	case int64:
		v = float64(t)
	default:
		return 0, toolFailure("invalid " + name + ": must be a number")
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, toolFailure("invalid " + name + ": must be a number")
	}
	return v, nil
}

func rpcSlackFailure(err error) error {
	var se *SlackError
	if errors.As(err, &se) {
		return toolFailure("Slack: " + se.Code)
	}
	return err
}

func rpcRowText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return string(t)
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func rpcRowOptionalString(v any) *string {
	if v == nil {
		return nil
	}
	s := rpcRowText(v)
	return &s
}

func rpcPtrText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func rpcMessageFloat(v any) (float64, error) {
	if v == nil {
		return 0, nil
	}
	return toFloat(v)
}

// pythonFloatStr matches str(float) for the Slack timestamps this package sends.
func pythonFloatStr(v float64) string {
	s := strconv.FormatFloat(v, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

func runFence(title, body string) string {
	return "<parataro:" + title + ">\n" + body + "\n</parataro>"
}

func jsonNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func canvasMetaJSON(meta map[string]any) string {
	parts := make([]string, 0, 4)
	for _, key := range []string{"id", "updated", "chars", "permalink"} {
		text, err := jsonNoEscape(meta[key])
		if err != nil {
			text = "null"
		}
		parts = append(parts, `"`+key+`": `+text)
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func runFactsJSON(facts map[string]any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(facts); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func runCallContextDict(sessionID string, run RunContext, runID, trigger string) map[string]any {
	ids := make([]string, 0, len(run.ReadableCanvasIDs))
	for id := range run.ReadableCanvasIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return map[string]any{
		"session_id":            sessionID,
		"kind":                  run.Kind,
		"requester":             anyOf(run.Requester),
		"space":                 anyOf(run.Space),
		"chat_id":               anyOf(run.ChatID),
		"thread_ts":             anyOf(run.ThreadTS),
		"viewing":               anyOf(run.Viewing),
		"personal_canvas_owner": anyOf(run.PersonalCanvasOwner),
		"space_canvas_of":       anyOf(run.SpaceCanvasOf),
		"can_post_to_space":     run.CanPostToSpace,
		"readable_canvas_ids":   ids,
		"run_id":                runID,
		"trigger":               trigger,
	}
}

func rpcMetaID(meta map[string]any, fallback string) string {
	if id, ok := meta["id"].(string); ok && id != "" {
		return id
	}
	return fallback
}

func rpcCanvasUpdated(meta map[string]any) *string {
	if s, ok := meta["updated"].(string); ok {
		return &s
	}
	return nil
}

func (c *Core) rpcResolveRun(ctx context.Context, args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	sessionID, err := rpcNonEmptyString(args, "session_id")
	if err != nil {
		return nil, err
	}
	messageText, _, err := rpcOptionalString(args, "message_text")
	if err != nil {
		return nil, err
	}
	cronJobID, _, err := rpcOptionalString(args, "cron_job_id")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}

	var (
		run     RunContext
		trigger string
	)
	if cronJobID != "" {
		row, err := store.One(ctx, "SELECT * FROM patrols WHERE job_id=?", cronJobID)
		if err != nil {
			return nil, err
		}
		if row != nil {
			space := rpcRowText(row["space"])
			info, err := c.Slack.ChannelInfo(ctx, space)
			if err != nil {
				return nil, rpcSlackFailure(err)
			}
			run, err = Resolve(ResolveInput{ChatID: space, ChatType: "group", ChannelInfo: info, Scheduled: true})
			if err != nil {
				return nil, toolFailure(err.Error())
			}
			trigger = "patrol"
		} else {
			timer, err := store.One(ctx, "SELECT * FROM timers WHERE job_id=?", cronJobID)
			if err != nil {
				return nil, err
			}
			if timer == nil {
				return nil, toolFailure("未登録の定期実行 " + cronJobID)
			}
			space := rpcRowText(timer["space"])
			requester := rpcRowOptionalString(timer["requester"])
			threadTS := rpcRowOptionalString(timer["thread_ts"])
			if space != "" {
				info, err := c.Slack.ChannelInfo(ctx, space)
				if err != nil {
					return nil, rpcSlackFailure(err)
				}
				run, err = Resolve(ResolveInput{
					ChatID: space, ChatType: "group", UserID: rpcPtrText(requester),
					ThreadID: rpcPtrText(threadTS), ChannelInfo: info, Scheduled: false,
				})
				if err != nil {
					return nil, toolFailure(err.Error())
				}
			} else {
				run = RunContext{Kind: DM, Requester: requester, ThreadTS: threadTS, PersonalCanvasOwner: requester}
			}
			trigger = "timer"
		}
	} else {
		rawEnv, hasEnv := args["env"]
		env, err := rpcRunEnvArg(rawEnv, hasEnv)
		if err != nil {
			return nil, err
		}
		if env.platform != "slack" || env.chatID == "" {
			return nil, toolFailure("Slack 以外からの実行")
		}
		var info map[string]any
		if !strings.HasPrefix(env.chatID, "D") {
			info, err = c.Slack.ChannelInfo(ctx, env.chatID)
			if err != nil {
				return nil, rpcSlackFailure(err)
			}
		}
		user := env.actorID
		if user == "" {
			user = env.userID
		}
		viewing := ViewingChannel(messageText)
		member := false
		if viewing != nil && *viewing != "" && strings.HasPrefix(env.chatID, "D") {
			member, err = c.Slack.IsMember(ctx, *viewing, user)
			if err != nil {
				var se *SlackError
				if errors.As(err, &se) && se.Code == "channel_not_found" {
					member = false
				} else if errors.As(err, &se) {
					return nil, toolFailure("Slack: " + se.Code)
				} else {
					return nil, toolFailure(err.Error())
				}
			}
		}
		run, err = Resolve(ResolveInput{
			ChatID: env.chatID, ChatType: env.chatType, UserID: user, ThreadID: env.threadID,
			MessageText: messageText, ChannelInfo: info, Scheduled: false, ViewingIsMember: member,
		})
		if err != nil {
			return nil, toolFailure(err.Error())
		}
		trigger = "message"
	}

	now := c.nowTime()
	runID := fmt.Sprintf("%s:%d", sessionID, now.UnixMilli())
	startedAt := float64(now.UnixNano()) / 1e9
	space := rpcPtrText(run.Space)
	requester := rpcPtrText(run.Requester)
	var lockKey any
	if space != "" || requester != "" {
		owner := space
		if owner == "" {
			owner = requester
		}
		thread := "-"
		if truthyStr(run.ThreadTS) {
			thread = *run.ThreadTS
		}
		lockKey = owner + ":" + thread
	}

	if trigger != "message" {
		stopped, err := c.stopped()
		if err != nil {
			return nil, err
		}
		if stopped {
			return map[string]any{"action": "block", "message": "[SILENT] stopped"}, nil
		}
		if c.MonthlyTokenCap > 0 {
			tokens, err := store.MonthTokens(ctx, nil)
			if err != nil {
				return nil, err
			}
			if tokens >= c.MonthlyTokenCap {
				text := fmt.Sprintf("parataro: 今月の使用量が上限 %d tokens に達したため、見回りとタイマーによる自発的な動きを止めています。", c.MonthlyTokenCap)
				if err := c.notifyOpsOnce(ctx, store, "cap", text); err != nil {
					return nil, err
				}
				return map[string]any{"action": "block", "message": "[SILENT] monthly cap"}, nil
			}
		}
	}

	facts := map[string]any{
		"now":     now.Format("2006-01-02 15:04 (Mon) MST"),
		"trigger": trigger,
	}
	for k, v := range run.ToDict() {
		facts[k] = v
	}
	if trigger == "patrol" {
		activity, found, err := c.patrolActivity(ctx, store, space)
		if err != nil {
			return nil, err
		}
		if !found {
			return map[string]any{"action": "block", "message": "[SILENT] no new activity"}, nil
		}
		facts["new_activity"] = activity
	}
	if trigger == "message" && requester != "" {
		row, err := store.One(ctx, "SELECT 1 FROM runs WHERE requester=? LIMIT 1", requester)
		if err != nil {
			return nil, err
		}
		facts["first_contact"] = row == nil
	}
	if requester != "" {
		var email any
		if c.Slack != nil {
			e, err := c.Slack.UserEmail(ctx, requester)
			if err == nil && e != nil {
				email = *e
			}
		}
		facts["requester_email"] = email
	}
	personal, err := c.canvasOf(ctx, run.PersonalCanvasOwner)
	if err != nil {
		return nil, err
	}
	spaceCanvas, err := c.canvasOf(ctx, run.SpaceCanvasOf)
	if err != nil {
		return nil, err
	}
	run = WithCanvases(run, personal, spaceCanvas)
	state := map[string]any{
		"session_id":   sessionID,
		"message_text": messageText,
		"run_id":       runID,
		"started_at":   startedAt,
		"trigger":      trigger,
		"lock_key":     lockKey,
		"context":      runCallContextDict(sessionID, run, runID, trigger),
		"facts":        facts,
		"canvases":     map[string]any{"personal": anyOf(personal), "space": anyOf(spaceCanvas)},
	}
	return map[string]any{"action": "ready", "state": state}, nil
}

func (c *Core) notifyOpsOnce(ctx context.Context, store Store, key, text string) error {
	monthKey := "notified:" + key + ":" + c.nowTime().Local().Format("2006-01")
	seen, err := store.Get(ctx, monthKey, nil)
	if err != nil {
		return err
	}
	if valueTruthy(seen) {
		return nil
	}
	if err := store.Put(monthKey, true); err != nil {
		return err
	}
	log.Printf("%s", text)
	if c.OpsChannel == "" {
		return nil
	}
	if c.Slack == nil {
		log.Printf("parataro: ops notify failed")
		return nil
	}
	if _, err := c.Slack.Call(ctx, "chat.postMessage", map[string]any{
		"channel": c.OpsChannel, "text": text,
	}, SlackCallOptions{}); err != nil {
		log.Printf("parataro: ops notify failed")
	}
	return nil
}

func (c *Core) patrolActivity(ctx context.Context, store Store, space string) (map[string]any, bool, error) {
	row, err := store.One(ctx, "SELECT watermark, reaction_watermark FROM patrols WHERE space=?", space)
	if err != nil {
		return nil, false, err
	}
	wmText := "0"
	rwm := 0.0
	if row != nil {
		wmText = rpcRowText(row["watermark"])
		rwm, err = toFloat(row["reaction_watermark"])
		if err != nil {
			return nil, false, err
		}
	}
	wm, err := strconv.ParseFloat(wmText, 64)
	if err != nil {
		return nil, false, err
	}
	oldest := "0"
	if wm != 0 {
		oldest = pythonFloatStr(wm - 7*86400)
	}
	msgs, err := c.Slack.HistorySince(ctx, space, oldest, 100)
	if err != nil {
		return nil, false, rpcSlackFailure(err)
	}
	bot, err := c.botUserID(ctx)
	if err != nil {
		return nil, false, rpcSlackFailure(err)
	}
	newMessages := []map[string]any{}
	threads := []map[string]any{}
	latest := wm
	for _, m := range msgs {
		ts, err := rpcMessageFloat(m["ts"])
		if err != nil {
			return nil, false, err
		}
		lr := 0.0
		if valueTruthy(m["latest_reply"]) {
			lr, err = rpcMessageFloat(m["latest_reply"])
			if err != nil {
				return nil, false, err
			}
		}
		user, userIsString := m["user"].(string)
		isBot := userIsString && user == bot
		human := !isBot && !truthy(m["bot_id"])
		if ts > wm && human {
			newMessages = append(newMessages, briefMessage(m))
		}
		if lr > wm {
			threads = append(threads, briefMessage(m))
		}
		latest = max(latest, ts, lr)
	}
	reactionRows, err := store.X(ctx, `SELECT ts, user, reaction, added, at FROM reactions
 WHERE channel=? AND at>? AND user!=?`, space, rwm, bot)
	if err != nil {
		return nil, false, err
	}
	reactions := make([]map[string]any, 0, len(reactionRows))
	for _, r := range reactionRows {
		item := map[string]any{}
		for k, v := range r {
			item[k] = v
		}
		if item["at"] != nil {
			at, err := toFloat(item["at"])
			if err != nil {
				return nil, false, err
			}
			iso := StoreISO(&at)
			if iso == nil {
				item["at"] = nil
			} else {
				item["at"] = *iso
			}
		}
		reactions = append(reactions, item)
	}
	if len(newMessages) == 0 && len(threads) == 0 && len(reactions) == 0 {
		return nil, false, nil
	}
	if _, err := store.X(ctx, "UPDATE patrols SET watermark=?, reaction_watermark=? WHERE space=?",
		strconv.FormatFloat(latest, 'f', 6, 64), c.nowSeconds(), space); err != nil {
		return nil, false, err
	}
	var since any
	if wm != 0 {
		iso := StoreISO(&wm)
		if iso != nil {
			since = *iso
		}
	}
	return map[string]any{
		"since":                    since,
		"new_messages":             newMessages,
		"threads_with_new_replies": threads,
		"reactions":                reactions,
	}, true, nil
}

func (c *Core) rpcBeginRun(ctx context.Context, args map[string]any) (map[string]any, error) {
	args = rpcArgsMap(args)
	rawState, ok := args["state"]
	if !ok || rawState == nil {
		return nil, toolFailure("invalid state: must be an object")
	}
	state, ok := rawState.(map[string]any)
	if !ok {
		return nil, toolFailure("invalid state: must be an object")
	}
	rawRunID, ok := state["run_id"]
	runID, isString := rawRunID.(string)
	if !ok || !isString || runID == "" {
		return nil, toolFailure("invalid state.run_id: must be a non-empty string")
	}
	rawTrigger, ok := state["trigger"]
	trigger, isString := rawTrigger.(string)
	if !ok || !isString || (trigger != "message" && trigger != "patrol" && trigger != "timer") {
		return nil, toolFailure("invalid state.trigger: must be message, patrol, or timer")
	}
	rawStarted, ok := state["started_at"]
	if !ok || rawStarted == nil {
		return nil, toolFailure("invalid state.started_at: must be a number")
	}
	startedAt, err := rpcNumberArg(rawStarted, "state.started_at")
	if err != nil {
		return nil, err
	}
	messageText := ""
	if raw, ok := state["message_text"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, toolFailure("invalid state.message_text: must be a string")
		}
		messageText = s
	}
	rawContext, ok := state["context"]
	if !ok || rawContext == nil {
		return nil, toolFailure("invalid state.context: must be an object")
	}
	contextData, err := json.Marshal(rawContext)
	if err != nil {
		return nil, toolFailure("invalid state.context: must be an object")
	}
	var cc CallContext
	if err := json.Unmarshal(contextData, &cc); err != nil {
		return nil, toolFailure("invalid state.context: must be an object")
	}
	run, err := requireContext(&cc)
	if err != nil {
		return nil, err
	}
	facts := map[string]any{}
	if raw, ok := state["facts"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, toolFailure("invalid state.facts: must be an object")
		}
		for k, v := range m {
			facts[k] = v
		}
	}
	var personalID, spaceID *string
	if raw, ok := state["canvases"]; ok && raw != nil {
		var canvases map[string]any
		switch t := raw.(type) {
		case map[string]any:
			canvases = t
		case map[string]string:
			canvases = make(map[string]any, len(t))
			for k, v := range t {
				canvases[k] = v
			}
		default:
			return nil, toolFailure("invalid state.canvases: must be an object")
		}
		for key, dst := range map[string]**string{"personal": &personalID, "space": &spaceID} {
			v, ok := canvases[key]
			if !ok || v == nil {
				continue
			}
			s, ok := v.(string)
			if !ok {
				return nil, toolFailure("invalid state.canvases." + key + ": must be a string")
			}
			*dst = &s
		}
	}
	waitedSeconds := 0.0
	if raw, ok := args["waited_seconds"]; ok && raw != nil {
		waitedSeconds, err = rpcNumberArg(raw, "waited_seconds")
		if err != nil {
			return nil, err
		}
	}
	busy := false
	if raw, ok := args["busy"]; ok && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return nil, toolFailure("invalid busy: must be a boolean")
		}
		busy = b
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}

	if busy {
		facts["another_run_in_progress_on_this_thread"] = true
	}
	space := rpcPtrText(run.Space)
	threadTS := rpcPtrText(run.ThreadTS)
	if waitedSeconds > 0 && space != "" && threadTS != "" {
		msgs, err := c.Slack.Replies(ctx, space, threadTS, 0)
		if err != nil {
			return nil, rpcSlackFailure(err)
		}
		threshold := startedAt - waitedSeconds
		newer := []map[string]any{}
		for _, m := range msgs {
			ts, err := rpcMessageFloat(m["ts"])
			if err != nil {
				return nil, err
			}
			if ts >= threshold {
				newer = append(newer, briefMessage(m))
			}
		}
		facts["posted_while_waiting"] = newer
	}

	blocks := []string{}
	records := []StoreCanvas{}
	personalText := ""
	spaceText := ""
	if truthyStr(personalID) && truthyStr(run.PersonalCanvasOwner) {
		content, meta, err := c.readCanvas(ctx, *personalID)
		if err != nil {
			return nil, rpcSlackFailure(err)
		}
		personalText = content
		records = append(records, StoreCanvas{
			ID: rpcMetaID(meta, *personalID), Role: "personal", Updated: rpcCanvasUpdated(meta),
		})
		blocks = append(blocks, runFence(
			fmt.Sprintf("personal canvas of <@%s> %s", *run.PersonalCanvasOwner, canvasMetaJSON(meta)), content))
	} else if truthyStr(run.PersonalCanvasOwner) {
		blocks = append(blocks, runFence("personal canvas", "(まだない)"))
	}
	if truthyStr(spaceID) && truthyStr(run.SpaceCanvasOf) {
		content, meta, err := c.readCanvas(ctx, *spaceID)
		if err != nil {
			return nil, rpcSlackFailure(err)
		}
		spaceText = content
		records = append(records, StoreCanvas{
			ID: rpcMetaID(meta, *spaceID), Role: "space", Updated: rpcCanvasUpdated(meta),
		})
		blocks = append(blocks, runFence(
			fmt.Sprintf("space canvas (CoC) of <#%s> %s", *run.SpaceCanvasOf, canvasMetaJSON(meta)), content))
	} else if truthyStr(run.SpaceCanvasOf) {
		defaultCoC, err := c.template("default-coc.md")
		if err != nil {
			return nil, err
		}
		spaceText = defaultCoC
		blocks = append(blocks, runFence("space canvas (CoC)", "(まだない。下の既定 CoC で動く)"))
		blocks = append(blocks, runFence("default CoC", defaultCoC))
		if truthyStr(run.Space) {
			row, err := store.One(ctx, "SELECT COUNT(*) n FROM runs WHERE space=? AND trigger='message'", *run.Space)
			if err != nil {
				return nil, err
			}
			if row == nil {
				return nil, errors.New("runs count row is missing")
			}
			n, err := toFloat(row["n"])
			if err != nil {
				return nil, err
			}
			facts["earlier_requests_here_without_coc"] = int64(n)
		}
	}
	if truthyStr(run.Space) {
		stats, err := store.ProactiveStats(ctx, run.Space, nil)
		if err != nil {
			return nil, err
		}
		facts["proactive_posts"] = stats
		tokens, err := store.MonthTokens(ctx, run.Space)
		if err != nil {
			return nil, err
		}
		facts["space_tokens_this_month"] = tokens
	}
	settings := Effective(personalText, spaceText)
	facts["settings"] = settings
	factsText, err := runFactsJSON(facts)
	if err != nil {
		return nil, err
	}
	blocks = append([]string{runFence("facts", factsText)}, blocks...)
	if trigger == "message" && c.Lake != nil {
		for _, block := range c.Lake.LinkedContext(ctx, messageText, rpcPtrText(run.Requester)) {
			blocks = append(blocks, runFence(block.Title, block.Body))
		}
	}
	if err := store.StartRun(runID, trigger, run.ToDict(), records); err != nil {
		return nil, err
	}
	return map[string]any{
		"action":   "continue",
		"context":  strings.Join(blocks, "\n\n"),
		"settings": settings,
	}, nil
}

func (c *Core) rpcRecordReplies(ctx context.Context, args map[string]any) (map[string]any, error) {
	runID, err := rpcNonEmptyString(rpcArgsMap(args), "run_id")
	if err != nil {
		return nil, err
	}
	store, err := c.rpcStore()
	if err != nil {
		return nil, err
	}
	row, err := store.One(ctx, "SELECT trigger, space, requester, thread_ts, started_at FROM runs WHERE id=?", runID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return map[string]any{"recorded": 0}, nil
	}
	startedAt, err := toFloat(row["started_at"])
	if err != nil {
		return nil, err
	}
	space := rpcRowText(row["space"])
	requester := rpcRowOptionalString(row["requester"])
	threadTS := rpcRowOptionalString(row["thread_ts"])
	chat := space
	if chat == "" {
		if !truthyStr(requester) {
			return map[string]any{"recorded": 0}, nil
		}
		dm, err := c.openDM(ctx, *requester)
		if err != nil {
			return nil, rpcSlackFailure(err)
		}
		chat = dm
	}
	var msgs []map[string]any
	if truthyStr(threadTS) {
		msgs, err = c.Slack.Replies(ctx, chat, *threadTS, 0)
	} else {
		msgs, err = c.Slack.HistorySince(ctx, chat, pythonFloatStr(startedAt), 0)
	}
	if err != nil {
		return nil, rpcSlackFailure(err)
	}
	recorded := 0
	if len(msgs) > 0 {
		bot, err := c.botUserID(ctx)
		if err != nil {
			return nil, rpcSlackFailure(err)
		}
		var recordThread *string
		if truthyStr(threadTS) {
			recordThread = threadTS
		}
		for _, m := range msgs {
			user, ok := m["user"].(string)
			if !ok || user != bot {
				continue
			}
			ts, ok := m["ts"].(string)
			if !ok {
				return nil, errors.New("message ts is missing")
			}
			at, err := strconv.ParseFloat(ts, 64)
			if err != nil {
				return nil, err
			}
			if at < startedAt {
				continue
			}
			id := runID
			if err := store.RecordPost(chat, &ts, &id, recordThread, requester, false); err != nil {
				return nil, err
			}
			recorded++
		}
	}
	return map[string]any{"recorded": recorded}, nil
}
