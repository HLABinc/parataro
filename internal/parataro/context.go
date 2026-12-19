package parataro

import (
	"errors"
	"regexp"
	"strings"
)

// Slack conversation kinds. C=channel (public or private), G=old private
// channel or group DM, D=DM.
const (
	DM             = "dm"
	PublicChannel  = "public_channel"
	PrivateChannel = "private_channel"
	GroupDM        = "group_dm"
	SplitView      = "split_view"
	Scheduled      = "scheduled" // a self-started run with no requester
)

var viewingRE = regexp.MustCompile(`^\[Slack app context: user is viewing channel ([A-Z0-9]+)\]`)
var sectionHeadingRE = regexp.MustCompile(`^(#{1,6})[` + pythonSpace + `]+(.*?)[` + pythonSpace + `]*$`)

// RunContext is the run's fixed context: who asked, in which Space, in what
// kind of place, and which Canvases it may read.
type RunContext struct {
	Kind                string
	Requester           *string // who Slack said posted; nil for a self-started run
	Space               *string // the conversation posts and the CoC go to; nil for a DM
	ChatID              *string // the conversation actually used (set for DMs too)
	ThreadTS            *string
	Viewing             *string // the channel open in split view (label only)
	PersonalCanvasOwner *string
	SpaceCanvasOf       *string
	CanPostToSpace      bool
	ReadableCanvasIDs   map[string]bool // not part of ToDict
}

// ToDict is the JSON shape Python's RunContext.to_dict emits.
func (c RunContext) ToDict() map[string]any {
	return map[string]any{
		"kind":                  c.Kind,
		"requester":             anyOf(c.Requester),
		"space":                 anyOf(c.Space),
		"chat_id":               anyOf(c.ChatID),
		"thread_ts":             anyOf(c.ThreadTS),
		"viewing":               anyOf(c.Viewing),
		"personal_canvas_owner": anyOf(c.PersonalCanvasOwner),
		"space_canvas_of":       anyOf(c.SpaceCanvasOf),
		"can_post_to_space":     c.CanPostToSpace,
	}
}

func anyOf(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// str is a non-nil pointer to a copy of s.
func str(s string) *string { return &s }

// strOrNil maps "" (Python None) to nil.
func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func truthyStr(s *string) bool { return s != nil && *s != "" }

// ViewingChannel pulls the open channel out of the label Hermes' Slack adapter
// puts at the front of the message in split view.
func ViewingChannel(text string) *string {
	m := viewingRE.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	return &m[1]
}

// Classify decides the kind of place from Slack's conversation info. When the
// info is missing it takes the narrowest reading (private).
func Classify(chatID, chatType string, channelInfo map[string]any) string {
	if chatType == "dm" && strings.HasPrefix(chatID, "D") {
		return DM
	}
	if truthy(channelInfo["is_im"]) {
		return DM
	}
	if truthy(channelInfo["is_mpim"]) {
		return GroupDM
	}
	if private, ok := channelInfo["is_private"].(bool); ok && !private {
		isChannel := true
		if v, ok := channelInfo["is_channel"]; ok {
			isChannel = truthy(v)
		}
		if isChannel {
			return PublicChannel
		}
	}
	return PrivateChannel
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// ResolveInput is the arguments of Python's resolve(); "" means None.
type ResolveInput struct {
	ChatID          string
	ChatType        string
	UserID          string
	ThreadID        string
	MessageText     string
	ChannelInfo     map[string]any
	Scheduled       bool
	ViewingIsMember bool
}

// Resolve decides what each kind of place reads (duplex). Mentioned people in
// the text never become the requester; only the poster Slack reported does.
//
//   - DM: the requester's personal Canvas only. In split view also that
//     channel's CoC, as long as the requester is a member of it — but no posts
//     to it and no CoC edits.
//   - Space: the requester's personal Canvas and the Space's CoC.
//   - Self-started run: the Space's CoC only.
//
// Errors are Python's ValueErrors.
func Resolve(in ResolveInput) (RunContext, error) {
	if in.Scheduled {
		if in.ChatID == "" {
			return RunContext{}, errors.New("scheduled run without a space")
		}
		if Classify(in.ChatID, "group", in.ChannelInfo) == DM {
			return RunContext{}, errors.New("scheduled run cannot target a DM as a space")
		}
		return RunContext{Kind: Scheduled, Space: str(in.ChatID), ChatID: str(in.ChatID),
			ThreadTS: strOrNil(in.ThreadID), SpaceCanvasOf: str(in.ChatID), CanPostToSpace: true}, nil
	}
	if in.UserID == "" {
		return RunContext{}, errors.New("message without a requester")
	}
	kind := Classify(in.ChatID, in.ChatType, in.ChannelInfo)
	if kind == DM {
		ctx := RunContext{Kind: DM, Requester: str(in.UserID), ChatID: str(in.ChatID),
			ThreadTS: strOrNil(in.ThreadID), PersonalCanvasOwner: str(in.UserID)}
		if viewing := ViewingChannel(in.MessageText); viewing != nil {
			ctx.Kind, ctx.Viewing = SplitView, viewing
			if in.ViewingIsMember {
				ctx.SpaceCanvasOf = viewing
			}
		}
		return ctx, nil
	}
	return RunContext{Kind: kind, Requester: str(in.UserID), Space: str(in.ChatID),
		ChatID: str(in.ChatID), ThreadTS: strOrNil(in.ThreadID),
		PersonalCanvasOwner: str(in.UserID), SpaceCanvasOf: str(in.ChatID),
		CanPostToSpace: true}, nil
}

// WithCanvases records the Canvas IDs the run decided to read. A Canvas the
// context does not name is never returned by the Canvas tools.
func WithCanvases(ctx RunContext, personal, space *string) RunContext {
	ids := map[string]bool{}
	if truthyStr(ctx.PersonalCanvasOwner) && truthyStr(personal) {
		ids[*personal] = true
	}
	if truthyStr(ctx.SpaceCanvasOf) && truthyStr(space) {
		ids[*space] = true
	}
	ctx.ReadableCanvasIDs = ids
	return ctx
}

// Section cuts one heading's section out of Markdown: up to the next heading of
// the same or a higher level. Missing heading gives "".
func Section(markdown, heading string) string {
	lines := splitLines(markdown)
	start, level := -1, 0
	for i, line := range lines {
		m := sectionHeadingRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if start < 0 {
			if strings.TrimSpace(m[2]) == heading {
				start, level = i, len(m[1])
			}
			continue
		}
		if len(m[1]) <= level {
			return strings.TrimSpace(strings.Join(lines[start:i], "\n"))
		}
	}
	if start < 0 {
		return ""
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n"))
}
