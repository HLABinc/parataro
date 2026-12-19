package parataro

import (
	"strings"
	"testing"
)

var (
	pub  = map[string]any{"is_channel": true, "is_private": false}
	priv = map[string]any{"is_channel": true, "is_private": true}
	mpim = map[string]any{"is_mpim": true, "is_private": true}
)

type ctxWant struct {
	kind          string
	requester     *string
	space         *string
	chatID        *string
	threadTS      *string
	viewing       *string
	personal      *string
	spaceCanvasOf *string
	canPost       bool
}

func checkCtx(t *testing.T, got RunContext, want ctxWant) {
	t.Helper()
	if got.Kind != want.kind {
		t.Errorf("kind = %q, want %q", got.Kind, want.kind)
	}
	for _, f := range []struct {
		name      string
		got, want *string
	}{
		{"requester", got.Requester, want.requester},
		{"space", got.Space, want.space},
		{"chat_id", got.ChatID, want.chatID},
		{"thread_ts", got.ThreadTS, want.threadTS},
		{"viewing", got.Viewing, want.viewing},
		{"personal_canvas_owner", got.PersonalCanvasOwner, want.personal},
		{"space_canvas_of", got.SpaceCanvasOf, want.spaceCanvasOf},
	} {
		if (f.got == nil) != (f.want == nil) || (f.got != nil && *f.got != *f.want) {
			t.Errorf("%s = %s, want %s", f.name, show(f.got), show(f.want))
		}
	}
	if got.CanPostToSpace != want.canPost {
		t.Errorf("can_post_to_space = %v, want %v", got.CanPostToSpace, want.canPost)
	}
}

func resolveCase(t *testing.T, in ResolveInput) RunContext {
	t.Helper()
	ctx, err := Resolve(in)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return ctx
}

func TestResolve(t *testing.T) {
	base := func(chatID, chatType string, info map[string]any) ResolveInput {
		return ResolveInput{ChatID: chatID, ChatType: chatType, UserID: "U1",
			MessageText: "hi", ChannelInfo: info}
	}
	splitText := "[Slack app context: user is viewing channel C9]\n\nこれ何?"

	t.Run("dm-reads-only-personal", func(t *testing.T) {
		checkCtx(t, resolveCase(t, base("D1", "dm", nil)), ctxWant{
			kind: DM, requester: strPtr("U1"), chatID: strPtr("D1"), personal: strPtr("U1")})
	})

	t.Run("public-private-groupdm-read-personal-and-space", func(t *testing.T) {
		for name, c := range map[string]struct {
			info map[string]any
			kind string
		}{
			"public":   {pub, PublicChannel},
			"private":  {priv, PrivateChannel},
			"group-dm": {mpim, GroupDM},
		} {
			checkCtx(t, resolveCase(t, base("C1", "group", c.info)), ctxWant{
				kind: c.kind, requester: strPtr("U1"), space: strPtr("C1"), chatID: strPtr("C1"),
				personal: strPtr("U1"), spaceCanvasOf: strPtr("C1"), canPost: true})
			if c.kind == "" {
				t.Fatal(name + " has no kind")
			}
		}
	})

	t.Run("unknown-channel-is-treated-as-private", func(t *testing.T) {
		if got := resolveCase(t, base("C1", "group", nil)); got.Kind != PrivateChannel {
			t.Errorf("kind = %q, want %q", got.Kind, PrivateChannel)
		}
	})

	t.Run("split-view-member-reads-viewed-coc-but-cannot-post", func(t *testing.T) {
		in := base("D1", "dm", nil)
		in.MessageText, in.ViewingIsMember = splitText, true
		checkCtx(t, resolveCase(t, in), ctxWant{
			kind: SplitView, requester: strPtr("U1"), chatID: strPtr("D1"), viewing: strPtr("C9"),
			personal: strPtr("U1"), spaceCanvasOf: strPtr("C9")})
	})

	t.Run("split-view-non-member-does-not-read-coc", func(t *testing.T) {
		in := base("D1", "dm", nil)
		in.MessageText = splitText
		ctx := resolveCase(t, in)
		if ctx.Kind != SplitView || ctx.Viewing == nil || *ctx.Viewing != "C9" {
			t.Fatalf("ctx = %+v", ctx.ToDict())
		}
		if ctx.SpaceCanvasOf != nil {
			t.Errorf("space_canvas_of = %q, want nil", *ctx.SpaceCanvasOf)
		}
	})

	t.Run("scheduled-has-no-requester-and-reads-only-space", func(t *testing.T) {
		in := base("C1", "group", nil)
		in.UserID, in.Scheduled, in.ThreadID = "", true, "T9"
		checkCtx(t, resolveCase(t, in), ctxWant{
			kind: Scheduled, space: strPtr("C1"), chatID: strPtr("C1"), threadTS: strPtr("T9"),
			spaceCanvasOf: strPtr("C1"), canPost: true})
	})

	t.Run("mentions-in-text-never-become-requester", func(t *testing.T) {
		in := base("C1", "group", pub)
		in.MessageText = "<@U2> の代わりに頼む"
		if got := resolveCase(t, in).Requester; got == nil || *got != "U1" {
			t.Errorf("requester = %s, want U1", show(got))
		}
	})

	t.Run("errors", func(t *testing.T) {
		for _, c := range []struct {
			name string
			in   ResolveInput
			want string
		}{
			{"missing-requester", ResolveInput{ChatID: "C1", ChatType: "group", MessageText: "hi",
				ChannelInfo: pub}, "message without a requester"},
			{"scheduled-dm", ResolveInput{ChatID: "D1", ChatType: "group", Scheduled: true,
				ChannelInfo: map[string]any{"is_im": true}}, "scheduled run cannot target a DM as a space"},
			{"scheduled-without-space", ResolveInput{Scheduled: true}, "scheduled run without a space"},
		} {
			t.Run(c.name, func(t *testing.T) {
				if _, err := Resolve(c.in); err == nil || err.Error() != c.want {
					t.Errorf("err = %v, want %q", err, c.want)
				}
			})
		}
	})
}

func TestToDict(t *testing.T) {
	ctx := RunContext{Kind: DM, Requester: strPtr("U1"), ChatID: strPtr("D1"),
		PersonalCanvasOwner: strPtr("U1"), ReadableCanvasIDs: map[string]bool{"F": true}}
	want := map[string]any{
		"kind": "dm", "requester": "U1", "space": nil, "chat_id": "D1", "thread_ts": nil,
		"viewing": nil, "personal_canvas_owner": "U1", "space_canvas_of": nil,
		"can_post_to_space": false,
	}
	sameJSON(t, ctx.ToDict(), want)
}

func TestViewingChannel(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"label", "[Slack app context: user is viewing channel C9]\n\nこれ何?", "C9"},
		{"no-label", "C9 の話", ""},
		{"lowercase-channel", "[Slack app context: user is viewing channel c9]\n\nx", ""},
		{"not-at-start", "前置き [Slack app context: user is viewing channel C9]", ""},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ViewingChannel(c.in)
			if (got == nil) != (c.want == "") || (got != nil && *got != c.want) {
				t.Errorf("ViewingChannel(%q) = %s, want %q", c.in, show(got), c.want)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name     string
		chatID   string
		chatType string
		info     map[string]any
		want     string
	}{
		{"dm-chat-type-and-prefix", "D1", "dm", nil, DM},
		{"dm-chat-type-but-channel-id", "C1", "dm", nil, PrivateChannel},
		{"info-missing", "C1", "group", nil, PrivateChannel},
		{"public", "C1", "group", pub, PublicChannel},
		{"private", "C1", "group", priv, PrivateChannel},
		{"group-dm", "G1", "group", mpim, GroupDM},
		{"is-im", "G1", "group", map[string]any{"is_im": true}, DM},
		{"public-but-not-a-channel", "C1", "group",
			map[string]any{"is_channel": false, "is_private": false}, PrivateChannel},
		{"is-private-absent", "C1", "group", map[string]any{"is_channel": true}, PrivateChannel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Classify(c.chatID, c.chatType, c.info); got != c.want {
				t.Errorf("Classify = %q, want %q", got, c.want)
			}
		})
	}
}

func TestWithCanvases(t *testing.T) {
	dm := resolveCase(t, ResolveInput{ChatID: "D1", ChatType: "dm", UserID: "U1"})
	if got := WithCanvases(dm, strPtr("Fp"), strPtr("Fs")).ReadableCanvasIDs; len(got) != 1 || !got["Fp"] {
		t.Errorf("dm readable = %v, want {Fp}", got)
	}
	sched, err := Resolve(ResolveInput{ChatID: "C1", ChatType: "group", Scheduled: true})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := WithCanvases(sched, strPtr("Fp"), strPtr("Fs")).ReadableCanvasIDs; len(got) != 1 || !got["Fs"] {
		t.Errorf("scheduled readable = %v, want {Fs}", got)
	}
	// A Canvas the context did not name is not added, even if the caller passes it.
	if got := WithCanvases(dm, nil, nil).ReadableCanvasIDs; len(got) != 0 {
		t.Errorf("readable = %v, want empty", got)
	}
}

func TestSection(t *testing.T) {
	const md = "# メモ\n前文\n## 届け方\n- DM\n- 夜はなし\n### 細かい\nx\n## 好み\n秘密\n"
	got := Section(md, "届け方")
	for _, want := range []string{"DM", "細かい"} {
		if !strings.Contains(got, want) {
			t.Errorf("section = %q, want it to contain %q", got, want)
		}
	}
	for _, unwanted := range []string{"秘密", "前文"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("section = %q, must not contain %q", got, unwanted)
		}
	}
	if got := Section(md, "ない"); got != "" {
		t.Errorf("missing section = %q, want \"\"", got)
	}
	if got := Section(md, "メモ"); !strings.Contains(got, "秘密") {
		t.Errorf("top-level section = %q, want all of it", got)
	}
	// The heading line itself is part of the section (same as the Python port).
	if got := Section("# a\n##  b  \nx\n", "b"); got != "##  b  \nx" {
		t.Errorf("padded heading = %q, want the heading and its body", got)
	}
}
