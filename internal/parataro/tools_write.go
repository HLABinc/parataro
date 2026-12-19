package parataro

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var slackChannelPattern = regexp.MustCompile(`^[CG][A-Z0-9]+$`)

func argStringPtr(args map[string]any, key string) (*string, error) {
	value, ok := args[key]
	if !ok || value == nil {
		return nil, nil
	}
	s, ok := value.(string)
	if !ok {
		return nil, toolFailure(fmt.Sprintf("invalid %s: must be a string", key))
	}
	return &s, nil
}

func (c *Core) template(name string) (string, error) {
	dir := c.TemplatesDir
	if dir == "" {
		home := os.Getenv("HERMES_HOME")
		if home == "" {
			return "", nil
		}
		dir = filepath.Join(home, "parataro")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// writable mirrors _writable: personal is only for its owner, space only while
// this run can post to the current Space.
func (c *Core) writable(ctx context.Context, run RunContext, target string) (*string, *string, error) {
	switch target {
	case "personal":
		if !truthyStr(run.Requester) || !truthyStr(run.PersonalCanvasOwner) || *run.PersonalCanvasOwner != *run.Requester {
			return nil, nil, toolFailure("この実行では個人 Canvas に書けません")
		}
		cid, err := c.canvasOf(ctx, run.Requester)
		return cid, run.Requester, err
	case "space":
		if !truthyStr(run.Space) || !run.CanPostToSpace {
			return nil, nil, toolFailure("この実行では Space Canvas に書けません")
		}
		cid, err := c.canvasOf(ctx, run.Space)
		return cid, run.Space, err
	default:
		return nil, nil, toolFailure("target は personal か space")
	}
}

func (c *Core) canvasCreate(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	target, err := argString(args, "target")
	if err != nil {
		return nil, err
	}
	markdown, err := argString(args, "markdown")
	if err != nil {
		return nil, err
	}
	title, err := argString(args, "title")
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	existing, owner, err := c.writable(ctx, run, target)
	if err != nil {
		return nil, err
	}
	if truthyStr(existing) {
		return map[string]any{"created": false, "canvas_id": *existing}, nil
	}
	md := markdown
	if md == "" {
		name := "default-coc.md"
		if target == "personal" {
			name = "personal-template.md"
		}
		md, err = c.template(name)
		if err != nil {
			return nil, err
		}
	}
	var cid string
	if target == "personal" {
		cid, err = c.createPersonal(ctx, *owner, md)
	} else {
		cid, err = c.createSpace(ctx, *owner, run.Kind, md, title)
	}
	if err != nil {
		return nil, err
	}
	if _, err := c.Store.X(ctx, "INSERT INTO canvases(owner,canvas_id,role,created_at) VALUES(?,?,?,?)",
		*owner, cid, target, c.nowSeconds()); err != nil {
		return nil, err
	}
	meta, err := c.Slack.FileMeta(ctx, cid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"created": true, "canvas_id": cid, "permalink": meta["permalink"]}, nil
}

func slackChannelID(r map[string]any) (string, error) {
	channel, _ := r["channel"].(map[string]any)
	id, _ := channel["id"].(string)
	if id == "" {
		return "", errors.New("Slack conversations.open response has no channel id")
	}
	return id, nil
}

func slackCanvasID(r map[string]any, method string) (string, error) {
	id, ok := r["canvas_id"].(string)
	if !ok {
		return "", errors.New("Slack " + method + " response has no canvas_id")
	}
	return id, nil
}

func (c *Core) createPersonal(ctx context.Context, user, md string) (string, error) {
	r, err := c.Slack.Call(ctx, "conversations.open", map[string]any{"users": user}, SlackCallOptions{})
	if err != nil {
		return "", err
	}
	dm, err := slackChannelID(r)
	if err != nil {
		return "", err
	}
	doc := map[string]any{"type": "markdown", "markdown": md}
	r, err = c.Slack.Call(ctx, "canvases.create", map[string]any{
		"title": "parataro メモ", "channel_id": dm, "document_content": doc,
	}, SlackCallOptions{})
	if err == nil {
		return slackCanvasID(r, "canvases.create")
	}
	var se *SlackError
	if !errors.As(err, &se) {
		return "", err
	}
	r, err = c.Slack.Call(ctx, "canvases.create", map[string]any{
		"title": "parataro メモ", "document_content": doc,
	}, SlackCallOptions{})
	if err != nil {
		return "", err
	}
	cid, err := slackCanvasID(r, "canvases.create")
	if err != nil {
		return "", err
	}
	meta, err := c.Slack.FileMeta(ctx, cid)
	if err != nil {
		return "", err
	}
	if _, err := c.Slack.Call(ctx, "chat.postMessage", map[string]any{
		"channel": dm, "text": "parataro メモを作りました: " + slackText(meta["permalink"]),
	}, SlackCallOptions{}); err != nil {
		return "", err
	}
	if _, err := c.Slack.Call(ctx, "canvases.access.set", map[string]any{
		"canvas_id": cid, "access_level": "write", "user_ids": []string{user},
	}, SlackCallOptions{}); err != nil {
		return "", err
	}
	return cid, nil
}

func (c *Core) createSpace(ctx context.Context, space, kind, md, title string) (string, error) {
	if title == "" {
		title = "parataro CoC"
	}
	doc := map[string]any{"type": "markdown", "markdown": md}
	if kind != GroupDM {
		r, err := c.Slack.Call(ctx, "conversations.canvases.create", map[string]any{
			"channel_id": space, "title": title, "document_content": doc,
		}, SlackCallOptions{})
		if err == nil {
			return slackCanvasID(r, "conversations.canvases.create")
		}
		var se *SlackError
		if !errors.As(err, &se) || se.Code != "channel_canvas_already_exists" {
			return "", err
		}
	}
	r, err := c.Slack.Call(ctx, "canvases.create", map[string]any{
		"title": title, "document_content": doc,
	}, SlackCallOptions{})
	if err != nil {
		return "", err
	}
	cid, err := slackCanvasID(r, "canvases.create")
	if err != nil {
		return "", err
	}
	meta, err := c.Slack.FileMeta(ctx, cid)
	if err != nil {
		return "", err
	}
	if _, err := c.Slack.Call(ctx, "chat.postMessage", map[string]any{
		"channel": space, "text": title + " を作りました: " + slackText(meta["permalink"]),
	}, SlackCallOptions{}); err != nil {
		return "", err
	}
	members, err := c.Slack.Members(ctx, space)
	if err != nil {
		return "", err
	}
	humans := []string{}
	if len(members) > 0 {
		bot, err := c.botUserID(ctx)
		if err != nil {
			return "", err
		}
		for _, user := range members {
			if user != bot {
				humans = append(humans, user)
			}
		}
	}
	for i := 0; i < len(humans); i += 20 {
		end := min(i+20, len(humans))
		if _, err := c.Slack.Call(ctx, "canvases.access.set", map[string]any{
			"canvas_id": cid, "access_level": "write", "user_ids": humans[i:end],
		}, SlackCallOptions{}); err != nil {
			return "", err
		}
	}
	return cid, nil
}

func (c *Core) canvasLock(cid string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canvasLocks == nil {
		c.canvasLocks = map[string]*sync.Mutex{}
	}
	lock := c.canvasLocks[cid]
	if lock == nil {
		lock = &sync.Mutex{}
		c.canvasLocks[cid] = lock
	}
	return lock
}

func (c *Core) canvasWrite(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	target, err := argString(args, "target")
	if err != nil {
		return nil, err
	}
	operation, err := argString(args, "operation")
	if err != nil {
		return nil, err
	}
	markdown, err := argString(args, "markdown")
	if err != nil {
		return nil, err
	}
	heading, err := argString(args, "section_heading")
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	cid, _, err := c.writable(ctx, run, target)
	if err != nil {
		return nil, err
	}
	if !truthyStr(cid) {
		return nil, toolFailure("Canvas がまだありません。先に parataro_canvas_create を呼んでください")
	}
	lock := c.canvasLock(*cid)
	lock.Lock()
	defer lock.Unlock()
	change := map[string]any{"operation": operation}
	switch operation {
	case "replace", "insert_after", "insert_before", "delete":
		if heading != "" {
			r, err := c.Slack.Call(ctx, "canvases.sections.lookup", map[string]any{
				"canvas_id": *cid, "criteria": map[string]any{"contains_text": heading},
			}, SlackCallOptions{})
			if err != nil {
				return nil, err
			}
			sections := slackList[map[string]any](r, "sections")
			if len(sections) == 0 {
				return nil, toolFailure("見出し「" + heading + "」が見つかりません")
			}
			id, ok := sections[0]["id"].(string)
			if !ok {
				return nil, errors.New("Slack canvases.sections.lookup section has no id")
			}
			change["section_id"] = id
		} else if operation == "insert_after" || operation == "insert_before" || operation == "delete" {
			return nil, toolFailure("この操作には section_heading が要ります")
		}
	}
	if operation != "delete" {
		change["document_content"] = map[string]any{"type": "markdown", "markdown": markdown}
	}
	if _, err := c.Slack.Call(ctx, "canvases.edit", map[string]any{
		"canvas_id": *cid, "changes": []map[string]any{change},
	}, SlackCallOptions{}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	delete(c.canvasCache, *cid)
	c.mu.Unlock()
	return map[string]any{"written": true, "canvas_id": *cid}, nil
}

type postAttachment struct {
	filename string
	content  string
}

func parseAttachment(args map[string]any) (*postAttachment, error) {
	raw, ok := args["attachment"]
	if !ok || raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, toolFailure("invalid attachment: must be an object")
	}
	if len(values) == 0 {
		return nil, nil
	}
	out := postAttachment{filename: "file.txt"}
	if v, ok := values["filename"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, toolFailure("invalid attachment.filename: must be a string")
		}
		out.filename = s
	}
	if v, ok := values["content"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, toolFailure("invalid attachment.content: must be a string")
		}
		out.content = s
	}
	if out.filename == "" {
		out.filename = "file.txt"
	}
	return &out, nil
}

func (c *Core) stopped() (bool, error) {
	path := c.StoppedPath
	if path == "" {
		home := os.Getenv("HERMES_HOME")
		if home == "" {
			return false, nil
		}
		path = filepath.Join(home, "parataro.stopped")
	}
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func firstString(a, b *string) *string {
	if a != nil && *a != "" {
		return a
	}
	return b
}

func (c *Core) openDM(ctx context.Context, user string) (string, error) {
	r, err := c.Slack.Call(ctx, "conversations.open", map[string]any{"users": user}, SlackCallOptions{})
	if err != nil {
		return "", err
	}
	return slackChannelID(r)
}

func (c *Core) resolveTarget(ctx context.Context, run RunContext, target string, threadTS *string) (string, *string, *string, error) {
	if target == "" || target == "here" {
		if truthyStr(run.Space) && run.CanPostToSpace {
			return *run.Space, firstString(threadTS, run.ThreadTS), nil, nil
		}
		if truthyStr(run.Requester) {
			dm, err := c.openDM(ctx, *run.Requester)
			if err != nil {
				return "", nil, nil, err
			}
			return dm, firstString(threadTS, run.ThreadTS), run.Requester, nil
		}
		return "", nil, nil, toolFailure("投稿先がありません")
	}
	if userIDPattern.MatchString(target) {
		dm, err := c.openDM(ctx, target)
		if err != nil {
			return "", nil, nil, err
		}
		return dm, threadTS, &target, nil
	}
	if slackChannelPattern.MatchString(target) {
		if run.Kind == SplitView && truthyStr(run.Viewing) && target == *run.Viewing {
			return "", nil, nil, toolFailure("split view からは開いているチャンネルに投稿しません")
		}
		return target, threadTS, nil, nil
	}
	return "", nil, nil, toolFailure("target は here / チャンネル ID / ユーザー ID")
}

func (c *Core) uploadAttachment(ctx context.Context, channel string, threadTS *string, text string, att *postAttachment) (*string, error) {
	data := []byte(att.content)
	up, err := c.Slack.Call(ctx, "files.getUploadURLExternal", map[string]any{
		"filename": att.filename, "length": len(data),
	}, SlackCallOptions{Form: true})
	if err != nil {
		return nil, err
	}
	uploadURL, ok := up["upload_url"].(string)
	if !ok {
		return nil, errors.New("Slack files.getUploadURLExternal response has no upload_url")
	}
	fileID, ok := up["file_id"].(string)
	if !ok {
		return nil, errors.New("Slack files.getUploadURLExternal response has no file_id")
	}
	if err := c.Slack.UploadExternal(ctx, uploadURL, data); err != nil {
		return nil, err
	}
	if _, err := c.Slack.Call(ctx, "files.completeUploadExternal", map[string]any{
		"files":           []map[string]any{{"id": fileID, "title": att.filename}},
		"channel_id":      channel,
		"thread_ts":       anyOf(threadTS),
		"initial_comment": anyOf(strOrNil(text)),
	}, SlackCallOptions{}); err != nil {
		return nil, err
	}
	attempts := 5
	if c.uploadPollAttempts > 0 {
		attempts = c.uploadPollAttempts
	}
	interval := time.Second
	if c.uploadPollInterval > 0 {
		interval = c.uploadPollInterval
	}
	for range attempts {
		info, err := c.Slack.FileMeta(ctx, fileID)
		if err != nil {
			return nil, err
		}
		shares, _ := info["shares"].(map[string]any)
		for _, rawKind := range shares {
			kind, _ := rawKind.(map[string]any)
			items, _ := kind[channel].([]any)
			for _, rawItem := range items {
				item, _ := rawItem.(map[string]any)
				ts, ok := item["ts"].(string)
				if !ok {
					return nil, nil
				}
				return &ts, nil
			}
		}
		time.Sleep(interval)
	}
	return nil, nil
}

func (c *Core) post(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	target, err := argString(args, "target")
	if err != nil {
		return nil, err
	}
	threadArg, err := argStringPtr(args, "thread_ts")
	if err != nil {
		return nil, err
	}
	text, err := argString(args, "text")
	if err != nil {
		return nil, err
	}
	att, err := parseAttachment(args)
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	if cc.RunID == "" || (cc.Trigger != "message" && cc.Trigger != "patrol" && cc.Trigger != "timer") {
		return nil, toolFailure(contextMissingError)
	}
	proactive := cc.Trigger == "patrol" || cc.Trigger == "timer"
	stopped, err := c.stopped()
	if err != nil {
		return nil, err
	}
	if stopped {
		return nil, toolFailure("全体停止中のため送りません")
	}
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	channel, threadTS, recipient, err := c.resolveTarget(ctx, run, target, threadArg)
	if err != nil {
		return nil, err
	}
	var ts *string
	if att != nil {
		ts, err = c.uploadAttachment(ctx, channel, threadTS, text, att)
	} else {
		var r map[string]any
		r, err = c.Slack.Call(ctx, "chat.postMessage", map[string]any{
			"channel": channel, "thread_ts": anyOf(threadTS), "text": text,
		}, SlackCallOptions{})
		if err == nil {
			s, ok := r["ts"].(string)
			if !ok {
				return nil, errors.New("Slack chat.postMessage response has no ts")
			}
			ts = &s
		}
	}
	if err != nil {
		return nil, err
	}
	if err := c.Store.RecordPost(channel, ts, strOrNil(cc.RunID), threadTS, recipient, proactive); err != nil {
		return nil, err
	}
	return map[string]any{"posted": true, "channel": channel, "ts": anyOf(ts), "thread_ts": anyOf(threadTS)}, nil
}

func (c *Core) ownPost(ctx context.Context, channel, ts string) error {
	if c.Store == nil {
		return errors.New("store is not configured")
	}
	ok, err := c.Store.IsBotPost(ctx, channel, ts)
	if err != nil {
		return err
	}
	if !ok {
		return toolFailure("自分の投稿ではありません")
	}
	return nil
}

func (c *Core) postEdit(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	channel, err := argString(args, "channel")
	if err != nil {
		return nil, err
	}
	ts, err := argString(args, "ts")
	if err != nil {
		return nil, err
	}
	text, err := argString(args, "text")
	if err != nil {
		return nil, err
	}
	if _, err := requireContext(cc); err != nil {
		return nil, err
	}
	if err := c.ownPost(ctx, channel, ts); err != nil {
		return nil, err
	}
	if _, err := c.Slack.Call(ctx, "chat.update", map[string]any{
		"channel": channel, "ts": ts, "text": text,
	}, SlackCallOptions{}); err != nil {
		return nil, err
	}
	return map[string]any{"edited": true}, nil
}

func (c *Core) postDelete(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	channel, err := argString(args, "channel")
	if err != nil {
		return nil, err
	}
	ts, err := argString(args, "ts")
	if err != nil {
		return nil, err
	}
	if _, err := requireContext(cc); err != nil {
		return nil, err
	}
	if err := c.ownPost(ctx, channel, ts); err != nil {
		return nil, err
	}
	if _, err := c.Slack.Call(ctx, "chat.delete", map[string]any{
		"channel": channel, "ts": ts,
	}, SlackCallOptions{}); err != nil {
		return nil, err
	}
	if _, err := c.Store.X(ctx, "UPDATE posts SET deleted=1 WHERE channel=? AND ts=?", channel, ts); err != nil {
		return nil, err
	}
	return map[string]any{"deleted": true}, nil
}

func (c *Core) note(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	text, err := argString(args, "text")
	if err != nil {
		return nil, err
	}
	if _, err := requireContext(cc); err != nil {
		return nil, err
	}
	if cc.RunID == "" {
		return nil, toolFailure(contextMissingError)
	}
	if c.Store == nil {
		return nil, errors.New("store is not configured")
	}
	runes := []rune(text)
	if len(runes) > 2000 {
		runes = runes[:2000]
	}
	noted, err := c.Store.Note(cc.RunID, string(runes))
	if err != nil {
		return nil, err
	}
	return map[string]any{"noted": noted}, nil
}

func (c *Core) react(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	channel, err := argString(args, "channel")
	if err != nil {
		return nil, err
	}
	ts, err := argString(args, "ts")
	if err != nil {
		return nil, err
	}
	name, err := argString(args, "name")
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	stopped, err := c.stopped()
	if err != nil {
		return nil, err
	}
	if stopped {
		return nil, toolFailure("全体停止中のため付けません")
	}
	if channel == "" && truthyStr(run.ChatID) {
		channel = *run.ChatID
	}
	if !(truthyStr(run.ChatID) && channel == *run.ChatID) && !(truthyStr(run.Space) && channel == *run.Space) {
		return nil, toolFailure("今いる場の投稿にだけ付けられます")
	}
	name = strings.Trim(name, ":")
	if ts == "" || name == "" {
		return nil, toolFailure("ts と name が要ります")
	}
	if _, err := c.Slack.Call(ctx, "reactions.add", map[string]any{
		"channel": channel, "timestamp": ts, "name": name,
	}, SlackCallOptions{}); err != nil {
		var se *SlackError
		if !errors.As(err, &se) || se.Code != "already_reacted" {
			return nil, err
		}
	}
	return map[string]any{"reacted": true, "channel": channel, "name": name}, nil
}

func (c *Core) filesConfig() (*Files, error) {
	if c.Files != nil {
		files := *c.Files
		if files.Slack == nil {
			files.Slack = c.Slack
		}
		if files.Home == "" {
			files.Home = os.Getenv("HERMES_HOME")
		}
		return &files, nil
	}
	home := os.Getenv("HERMES_HOME")
	if home == "" {
		return nil, errors.New("files is not configured")
	}
	return &Files{Home: home, Slack: c.Slack}, nil
}

func (c *Core) fileFetch(ctx context.Context, args map[string]any, cc *CallContext) (map[string]any, error) {
	fileID, err := argString(args, "file_id")
	if err != nil {
		return nil, err
	}
	run, err := requireContext(cc)
	if err != nil {
		return nil, err
	}
	dm := ""
	if run.Kind == DM && truthyStr(run.Requester) {
		dm, err = c.openDM(ctx, *run.Requester)
		if err != nil {
			return nil, err
		}
	}
	files, err := c.filesConfig()
	if err != nil {
		return nil, err
	}
	r, err := files.Fetch(ctx, fileID, FileAllowedChannels(run, dm))
	if err != nil {
		return nil, err
	}
	if ok, _ := r["ok"].(bool); !ok {
		return nil, toolFailure("取り直せませんでした: " + slackText(r["error"]))
	}
	return map[string]any{
		"sandbox_path": r["sandbox_path"], "name": r["name"], "mimetype": r["mimetype"],
		"size": r["size"], "host_path": r["path"],
	}, nil
}
