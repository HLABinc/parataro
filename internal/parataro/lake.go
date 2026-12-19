package parataro

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	lakeTS           = `[0-9]{10}\.[0-9]{6}`
	lakeTail         = `\n[A-Z0-9]+\n[0-9a-f]{64}(?:$|\n)`
	lakeMarker       = "\nslack-live-message\n"
	lakeSlackTimeout = 4 * time.Second
	lakeSearchLimit  = 30 * time.Second
	lakeTurnTimeout  = 2*lakeSlackTimeout + lakeSearchLimit
	lakeMaxMessages  = 40

	LakeUnread = "リンク先を読めませんでした。Lake への反映が数分遅れているか、検索対象外の可能性があります（Slack は番号付きチャンネルのみ）。"
)

var (
	lakeSlots     = make(chan struct{}, 6)
	lakeValidTS   = regexp.MustCompile(`^` + lakeTS + `$`)
	lakePermalink = regexp.MustCompile(`(?i)(?:https?://(?:[a-z0-9-]+\.)*slack\.com/)?archives/([CGD][A-Z0-9]{1,20})/p([0-9]{16})`)
	lakeRecordEnd = regexp.MustCompile(`\n(?:(` + lakeTS + `)\n)?(` + lakeTS + `)\n([A-Z0-9]+)\n[0-9a-f]{64}`)
	lakeNumbered  = regexp.MustCompile(`^[0-9]{3}_`)
)

type LakePermalink struct {
	Channel, TS string
	ThreadTS    *string
}

func lakeSpace(c byte) bool { return strings.IndexByte(" \t\n\r\f\v", c) >= 0 }

func lakeLinkEnd(text string, end int) bool {
	return end == len(text) || lakeSpace(text[end]) || strings.ContainsRune("<>|)]", rune(text[end])) ||
		(strings.ContainsRune(".,!?", rune(text[end])) && (end+1 == len(text) || lakeSpace(text[end+1]) || text[end+1] == '<' || text[end+1] == '>'))
}

// LakePermalinks returns the first three distinct Slack links, in input order.
func LakePermalinks(text string) []LakePermalink {
	text = html.UnescapeString(text)
	links := []LakePermalink{}
	for pos := 0; pos < len(text); {
		m := lakePermalink.FindStringSubmatchIndex(text[pos:])
		if m == nil {
			break
		}
		start, end := pos+m[0], pos+m[1]
		channel := strings.ToUpper(text[pos+m[2] : pos+m[3]])
		digits := text[pos+m[4] : pos+m[5]]
		pos = start + 1
		if start > 0 && !lakeSpace(text[start-1]) && !strings.ContainsRune("<([", rune(text[start-1])) {
			continue
		}
		if strings.IndexFunc(text[start:end], func(c rune) bool { return c > 127 }) >= 0 {
			continue // Python's case folding here is ASCII-only
		}
		query := ""
		if end < len(text) && text[end] == '?' {
			q := end + 1
			for q < len(text) && !lakeSpace(text[q]) && !strings.ContainsRune("<>|)]", rune(text[q])) {
				q++
			}
			query, end = text[end+1:q], q
		}
		if !lakeLinkEnd(text, end) {
			continue
		}
		pos = end
		link := LakePermalink{Channel: channel, TS: digits[:10] + "." + digits[10:]}
		for param := range strings.SplitSeq(query, "&") {
			key, value, _ := strings.Cut(param, "=")
			if key, _ = url.QueryUnescape(key); key == "thread_ts" && value != "" {
				root, err := url.QueryUnescape(value)
				if err == nil && lakeValidTS.MatchString(root) && root <= link.TS {
					link.ThreadTS = str(root)
				}
				break
			}
		}
		i := slices.IndexFunc(links, func(prev LakePermalink) bool { return prev.Channel == link.Channel && prev.TS == link.TS })
		switch {
		case i < 0 && len(links) < 3:
			links = append(links, link)
		case i >= 0 && links[i].ThreadTS == nil:
			links[i].ThreadTS = link.ThreadTS
		}
	}
	return links
}

// LakeResolver provides Slack-first permalink context. Slack does one form
// request, with no retries, observing ctx's deadline. Without Slack access
// checks, the resolver fails closed instead of querying the index.
type LakeResolver struct {
	URL, Token string
	HTTP       *http.Client
	Slack      func(ctx context.Context, method string, params map[string]string) (map[string]any, error)

	turnTimeout time.Duration // test override
	slots       chan struct{} // test override
}

type LakeBlock struct {
	Title, Body string
}

// LinkedContext resolves up to three links without making the caller wait for
// a stuck worker past the turn deadline. A blocked worker keeps its slot.
func (r LakeResolver) LinkedContext(ctx context.Context, text, requester string) []LakeBlock {
	links := LakePermalinks(text)
	blocks := make([]LakeBlock, len(links))
	if len(links) == 0 {
		return blocks
	}
	limit := r.turnTimeout
	if limit == 0 {
		limit = lakeTurnTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	slots := r.slots
	if slots == nil {
		slots = lakeSlots
	}
	type job struct{ final, partial chan string }
	jobs := make([]job, len(links))
	for i, link := range links {
		blocks[i] = LakeBlock{"linked Slack thread " + link.Channel + " " + link.TS, LakeUnread}
		if requester == "" || r.Slack == nil || ctx.Err() != nil {
			continue
		}
		select {
		case slots <- struct{}{}:
			j := job{make(chan string, 1), make(chan string, 1)}
			jobs[i] = j
			go func() {
				defer func() { <-slots }()
				j.final <- r.linkedBody(ctx, link, requester, func(body string) { j.partial <- body })
			}()
		default:
		}
	}
	for i, j := range jobs {
		if j.final == nil {
			continue
		}
		select {
		case blocks[i].Body = <-j.final:
		case <-ctx.Done():
			select {
			case blocks[i].Body = <-j.final:
			default:
				select {
				case blocks[i].Body = <-j.partial:
				default:
				}
			}
		}
	}
	return blocks
}

func (r LakeResolver) linkedBody(ctx context.Context, link LakePermalink, requester string, partial func(string)) string {
	slackCtx, stopSlack := context.WithTimeout(ctx, lakeSlackTimeout)
	member, err := r.slackMember(slackCtx, link.Channel, requester)
	if err == nil && member {
		messages, incomplete := r.slackThread(slackCtx, link)
		if len(messages) > 0 {
			stopSlack()
			return lakeRender(messages, link.TS, "Slack", incomplete)
		}
	}
	stopSlack()
	accessCtx, stopAccess := context.WithTimeout(ctx, lakeSlackTimeout)
	allowed := r.lakeAllowed(accessCtx, link.Channel, requester, member)
	stopAccess()
	if allowed {
		lakeCtx, stopLake := context.WithTimeout(ctx, lakeSearchLimit)
		defer stopLake()
		messages, incomplete := r.lakeThread(lakeCtx, link.Channel, link.TS, partial)
		if len(messages) > 0 {
			return lakeRender(messages, link.TS, "Lake", incomplete)
		}
	}
	return LakeUnread
}

func (r LakeResolver) slackCall(ctx context.Context, timeout time.Duration, method string, params map[string]string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.Slack(ctx, method, params)
}

func lakeString(v any) string        { s, _ := v.(string); return s }
func lakeMap(v any) map[string]any   { m, _ := v.(map[string]any); return m }
func lakeArray(v any) []any          { a, _ := v.([]any); return a }
func lakeBool(v any, want bool) bool { b, ok := v.(bool); return ok && b == want }

func lakeCursor(resp map[string]any, field string) string {
	return lakeString(lakeMap(resp[field])["next_cursor"])
}

func (r LakeResolver) slackMember(ctx context.Context, channel, requester string) (bool, error) {
	cursor := ""
	for {
		params := map[string]string{"channel": channel, "limit": "200"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		resp, err := r.slackCall(ctx, 2*time.Second, "conversations.members", params)
		if err != nil {
			return false, err
		}
		for _, member := range lakeArray(resp["members"]) {
			if lakeString(member) == requester {
				return true, nil
			}
		}
		next := lakeCursor(resp, "response_metadata")
		if next == "" || next == cursor {
			return false, nil
		}
		cursor = next
	}
}

func (r LakeResolver) lakeAllowed(ctx context.Context, channel, requester string, member bool) bool {
	if !strings.HasPrefix(channel, "C") {
		return false
	}
	resp, err := r.slackCall(ctx, 2*time.Second, "conversations.info", map[string]string{"channel": channel})
	info := lakeMap(resp["channel"])
	if err != nil || !lakeBool(info["is_channel"], true) || !lakeBool(info["is_private"], false) ||
		!lakeBool(info["is_ext_shared"], false) || truthy(info["is_pending_ext_shared"]) || !lakeNumbered.MatchString(lakeString(info["name"])) {
		return false
	}
	if member {
		return true
	}
	resp, err = r.slackCall(ctx, 2*time.Second, "users.info", map[string]string{"user": requester})
	user := lakeMap(resp["user"])
	team := lakeString(info["context_team_id"])
	return err == nil && !truthy(info["is_org_shared"]) && team != "" && team == lakeString(user["team_id"]) &&
		lakeBool(user["is_restricted"], false) && lakeBool(user["is_ultra_restricted"], false) &&
		!truthy(user["deleted"]) && !truthy(user["is_stranger"]) && !truthy(user["is_bot"])
}

type lakeMessage struct {
	ts, thread, user, bot, text string
}

func (r LakeResolver) slackThread(ctx context.Context, link LakePermalink) ([]lakeMessage, bool) {
	page := func(ts, cursor string) (map[string]any, error) {
		params := map[string]string{"channel": link.Channel, "ts": ts, "limit": "100"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		return r.slackCall(ctx, 3*time.Second, "conversations.replies", params)
	}
	root := link.TS
	if truthyStr(link.ThreadTS) {
		root = *link.ThreadTS
	}
	resp, err := page(root, "")
	if err != nil {
		return nil, false
	}
	raw := lakeArray(resp["messages"])
	if !truthyStr(link.ThreadTS) && len(raw) != 0 {
		if parent := lakeString(lakeMap(raw[0])["thread_ts"]); parent != "" && parent != link.TS {
			root = parent
			resp, err = page(root, "")
			if err != nil {
				return nil, false
			}
			raw = lakeArray(resp["messages"])
		}
	}
	// shortcut: four Slack pages; increase only if real threads exceed the bound.
	for range 3 {
		cursor := lakeCursor(resp, "response_metadata")
		if cursor == "" {
			break
		}
		next, err := page(root, cursor)
		if err != nil {
			break
		}
		resp = next
		raw = append(raw, lakeArray(resp["messages"])...)
	}
	messages := make([]lakeMessage, 0, len(raw))
	found := false
	for _, value := range raw {
		m := lakeMap(value)
		ts := lakeString(m["ts"])
		if ts == "" {
			continue
		}
		thread := ts
		if v, ok := m["thread_ts"]; ok {
			thread = lakeString(v)
		}
		messages = append(messages, lakeMessage{ts, thread, lakeString(m["user"]), lakeString(m["bot_id"]), lakeString(m["text"])})
		found = found || ts == link.TS
	}
	if !found {
		return nil, false
	}
	return messages, truthy(resp["has_more"]) || lakeCursor(resp, "response_metadata") != ""
}

// lakeMCP does not follow redirects or enable MCP session headers; the Python
// endpoint only negotiates its protocol version.
type lakeMCP struct {
	url, token, version string
	http                http.Client
}

func (r LakeResolver) openMCP(ctx context.Context) (*lakeMCP, error) {
	c := &lakeMCP{url: r.URL, token: r.Token}
	if r.HTTP != nil {
		c.http = *r.HTTP
	}
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var init struct{ ProtocolVersion *string }
	err := c.rpc(ctx, "initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "parataro", "version": "1"}}, &init)
	if err != nil {
		return nil, err
	}
	if init.ProtocolVersion == nil {
		return nil, errors.New("Lake MCP response missing protocolVersion")
	}
	c.version = *init.ProtocolVersion
	return c, c.rpc(ctx, "notifications/initialized", map[string]any{}, nil)
}

func (c *lakeMCP) rpc(ctx context.Context, method string, params map[string]any, result any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("permalink lookup deadline: %w", err)
	}
	payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if result != nil {
		payload["id"] = 1
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid Lake MCP URL")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.version != "" {
		req.Header.Set("MCP-Protocol-Version", c.version)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("permalink lookup deadline: %w", ctx.Err())
		}
		return errors.New("Lake MCP request failed") // do not expose the URL or credentials
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Lake MCP HTTP %d", resp.StatusCode)
	}
	if result == nil {
		return nil
	}
	var packet struct {
		ID     json.RawMessage
		Result json.RawMessage
	}
	mimeType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mimeType == "text/event-stream" {
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadBytes('\n')
			if ctx.Err() != nil {
				return fmt.Errorf("permalink lookup deadline: %w", ctx.Err())
			}
			if bytes.HasPrefix(line, []byte("data:")) {
				packet.ID, packet.Result = nil, nil
				if err := json.Unmarshal(line[5:], &packet); err != nil {
					return err
				}
				if id, err := strconv.ParseFloat(string(packet.ID), 64); err == nil && id == 1 || string(packet.ID) == "true" {
					break
				}
			}
			if err != nil {
				return errors.New("Lake MCP response missing")
			}
		}
	} else {
		dec := json.NewDecoder(resp.Body)
		if err := dec.Decode(&packet); err != nil {
			return err
		}
	}
	if packet.Result == nil {
		return errors.New("Lake MCP response missing result")
	}
	return json.Unmarshal(packet.Result, result)
}

func (c *lakeMCP) search(ctx context.Context, pattern, start, cursor string) (map[string]any, error) {
	stamp, err := strconv.ParseFloat(start, 64)
	if err != nil {
		return nil, err
	}
	whole, frac := math.Modf(stamp - 1)
	from := time.Unix(int64(whole), int64(math.RoundToEven(frac*1e6))*1000).UTC()
	layout := "2006-01-02T15:04:05-07:00"
	if from.Nanosecond() != 0 {
		layout = "2006-01-02T15:04:05.000000-07:00"
	}
	args := map[string]any{"pattern": pattern, "limit": 100, "types": []string{"slack"}, "from": from.Format(layout)}
	if cursor != "" {
		args["cursor"] = cursor
	}
	var result map[string]any
	if err := c.rpc(ctx, "tools/call", map[string]any{"name": "regex_search", "arguments": args}, &result); err != nil {
		return nil, err
	}
	if truthy(result["isError"]) {
		return nil, errors.New("Lake regex_search failed")
	}
	content := lakeArray(result["content"])
	if len(content) == 0 {
		return nil, errors.New("Lake regex_search response missing content")
	}
	var page map[string]any
	if err := json.Unmarshal([]byte(lakeString(lakeMap(content[0])["text"])), &page); err != nil {
		return nil, err
	}
	return page, nil
}

type lakeRecord struct {
	stamp time.Time
	msg   lakeMessage
}

func lakeCollect(records []any, channel string, out map[string]lakeRecord) {
	prefix := "slack-message:" + channel + ":"
	for _, value := range records {
		r := lakeMap(value)
		if lakeString(r["source_type"]) != "slack" {
			continue
		}
		ts, ok := strings.CutPrefix(lakeString(lakeMap(r["metadata"])["source_object_id"]), prefix)
		if !ok || !lakeValidTS.MatchString(ts) {
			continue
		}
		timestamp := lakeString(r["timestamp"])
		if len(timestamp) > 10 && timestamp[10] == ' ' {
			timestamp = timestamp[:10] + "T" + timestamp[11:]
		}
		stamp, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			stamp, err = time.Parse("2006-01-02T15:04:05-0700", timestamp)
		}
		if previous, exists := out[ts]; err != nil || (exists && !stamp.Truncate(time.Microsecond).After(previous.stamp)) {
			continue
		}
		snippet := lakeString(r["snippet"])
		matches := lakeRecordEnd.FindAllStringSubmatchIndex(snippet, -1)
		for i := len(matches) - 1; i >= 0; i-- {
			m := matches[i]
			if (m[1] != len(snippet) && snippet[m[1]] != '\n') || snippet[m[4]:m[5]] != ts {
				continue
			}
			before := snippet[:m[0]]
			_, text, hasMarker := strings.Cut(before, lakeMarker)
			if !hasMarker {
				if !strings.HasPrefix(before, "...") {
					continue
				}
				// shortcut: use hit-centered snippets until the server supplies full bodies.
				text = "[Lake 抜粋] " + before
			}
			thread := ts
			if m[2] >= 0 {
				thread = snippet[m[2]:m[3]]
			}
			out[ts] = lakeRecord{stamp.Truncate(time.Microsecond), lakeMessage{ts, thread, snippet[m[6]:m[7]], "", text}}
			break
		}
	}
}

func (r LakeResolver) lakeThread(ctx context.Context, channel, linked string, partial func(string)) ([]lakeMessage, bool) {
	c, err := r.openMCP(ctx)
	if err != nil {
		return nil, false
	}
	records := map[string]lakeRecord{}
	search := func(ts string, thread bool, pages int) (bool, error) {
		// The payload timestamp (not the envelope) narrows the lookup to one
		// message first, so a slow thread search leaves something to show.
		pattern := `(?m)^` + regexp.QuoteMeta(ts)
		if thread {
			pattern += `(?:\n` + lakeTS + `)?`
		}
		pattern += lakeTail
		cursor := ""
		for range pages {
			page, err := c.search(ctx, pattern, ts, cursor)
			if err != nil {
				return false, err
			}
			if _, ok := page["matches"].([]any); !ok || lakeMap(page["header"]) == nil {
				return false, errors.New("Lake regex_search response missing matches or header")
			}
			lakeCollect(lakeArray(page["matches"]), channel, records)
			cursor = lakeCursor(page, "header")
			if cursor == "" {
				break
			}
		}
		return cursor != "", nil
	}
	if _, err := search(linked, false, 1); err != nil {
		return nil, false
	}
	item, ok := records[linked]
	if !ok {
		return nil, false
	}
	root := item.msg.thread
	partial(lakeRender([]lakeMessage{item.msg}, linked, "Lake", true))
	// shortcut: two newest pages plus a direct lookup if the parent is missing.
	incomplete, err := search(root, true, 2)
	if _, ok := records[root]; !ok && err == nil {
		_, err = search(root, false, 1)
	}
	if records[linked].msg.thread != root {
		return []lakeMessage{records[linked].msg}, true
	}
	messages := []lakeMessage{}
	for _, record := range records {
		if record.msg.thread == root || record.msg.ts == root {
			messages = append(messages, record.msg)
		}
	}
	_, found := records[root]
	return messages, incomplete || err != nil || !found
}

func lakeRender(messages []lakeMessage, linked, source string, incomplete bool) string {
	escape := strings.NewReplacer("</parataro>", "&lt;/parataro&gt;", "<parataro:", "&lt;parataro:")
	byTS := func(a, b lakeMessage) int { return strings.Compare(a.ts, b.ts) }
	root := slices.MinFunc(messages, byTS)
	priority := func(m lakeMessage) int {
		if m.ts == linked {
			return 0
		}
		if m.ts == root.ts && root.thread == root.ts {
			return 1
		}
		return 2
	}
	ordered := slices.Clone(messages)
	slices.SortStableFunc(ordered, func(a, b lakeMessage) int {
		if p := priority(a) - priority(b); p != 0 {
			return p
		}
		return byTS(b, a)
	})
	remaining := 3600
	rows := []lakeMessage{}
	for _, m := range ordered[:min(len(ordered), lakeMaxMessages)] {
		user := m.user
		if user == "" {
			user = m.bot
		}
		if user == "" {
			user = "?"
		}
		prefix := m.ts + " " + user + ": "
		if m.ts == linked {
			prefix = "[リンク先] " + prefix
		}
		prefix = escape.Replace(prefix)
		prefixLen := len([]rune(prefix))
		if remaining <= prefixLen+2 {
			break
		}
		text := escape.Replace(m.text)
		runes := []rune(text)
		length := min(900, remaining-prefixLen-2)
		incomplete = incomplete || len(runes) > length || strings.HasPrefix(text, "[Lake 抜粋]")
		if len(runes) > length {
			runes = append(runes[:length], '…')
		}
		rows = append(rows, lakeMessage{ts: m.ts, text: prefix + string(runes)})
		remaining -= prefixLen + len(runes) + 1
	}
	// Python sorts final (timestamp, rendered row) tuples.
	slices.SortFunc(rows, func(a, b lakeMessage) int {
		if cmp := byTS(a, b); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.text, b.text)
	})
	var body strings.Builder
	body.WriteString("取得元: " + source)
	if incomplete || len(rows) < len(messages) {
		body.WriteString("（一部のみ）")
	}
	for _, row := range rows {
		body.WriteByte('\n')
		body.WriteString(row.text)
	}
	return body.String()
}
