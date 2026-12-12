package parataro

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
)

// parity.json is generated from the Python plugin by a read-only run (see the
// notes key in the file). It pins the Python behavior, not ours: every case is
// replayed against the Go port here.
type parityFile struct {
	Settings paritySettings `json:"settings"`
	Context  parityContext  `json:"context"`
	Jev      []parityJev    `json:"jev"`
	Gate     []parityGate   `json:"gate"`
}

type paritySettings struct {
	Parse []struct {
		Name string            `json:"name"`
		In   *string           `json:"in"`
		Out  map[string]string `json:"out"`
	} `json:"parse"`
	Effective []struct {
		Name     string            `json:"name"`
		Personal *string           `json:"personal"`
		Space    *string           `json:"space"`
		Out      map[string]string `json:"out"`
	} `json:"effective"`
	Allowlist []struct {
		Name     string            `json:"name"`
		Settings map[string]string `json:"settings"`
		Out      []string          `json:"out"`
	} `json:"allowlist"`
	WorkFolderID []struct {
		Name string  `json:"name"`
		In   *string `json:"in"`
		Out  *string `json:"out"`
	} `json:"workFolderId"`
}

type parityResolveInput struct {
	ChatID          string         `json:"chat_id"`
	ChatType        string         `json:"chat_type"`
	UserID          *string        `json:"user_id"`
	ThreadID        *string        `json:"thread_id"`
	MessageText     *string        `json:"message_text"`
	ChannelInfo     map[string]any `json:"channel_info"`
	Scheduled       bool           `json:"scheduled"`
	ViewingIsMember bool           `json:"viewing_is_member"`
}

func (in parityResolveInput) resolveInput() ResolveInput {
	return ResolveInput{ChatID: in.ChatID, ChatType: in.ChatType, UserID: strOf(in.UserID),
		ThreadID: strOf(in.ThreadID), MessageText: strOf(in.MessageText),
		ChannelInfo: in.ChannelInfo, Scheduled: in.Scheduled, ViewingIsMember: in.ViewingIsMember}
}

type parityContext struct {
	ViewingChannel []struct {
		Name string  `json:"name"`
		In   *string `json:"in"`
		Out  *string `json:"out"`
	} `json:"viewingChannel"`
	Classify []struct {
		Name        string         `json:"name"`
		ChatID      string         `json:"chatId"`
		ChatType    string         `json:"chatType"`
		ChannelInfo map[string]any `json:"channelInfo"`
		Out         string         `json:"out"`
	} `json:"classify"`
	Resolve []struct {
		Name  string             `json:"name"`
		In    parityResolveInput `json:"in"`
		Out   map[string]any     `json:"out"`
		Error string             `json:"error"`
	} `json:"resolve"`
	WithCanvases []struct {
		Name     string   `json:"name"`
		Base     string   `json:"base"`
		Personal *string  `json:"personal"`
		Space    *string  `json:"space"`
		Out      []string `json:"out"`
	} `json:"withCanvases"`
	Section []struct {
		Name     string `json:"name"`
		Markdown string `json:"markdown"`
		Heading  string `json:"heading"`
		Out      string `json:"out"`
	} `json:"section"`
}

type parityJev struct {
	Name                 string            `json:"name"`
	Tool                 string            `json:"tool"`
	Arguments            any               `json:"arguments"`
	InternalDomains      []string          `json:"internalDomains"`
	ShareWithoutApproval []string          `json:"shareWithoutApproval"`
	Payload              any               `json:"payload"`
	Headers              map[string]string `json:"headers"`
	URL                  string            `json:"url"`
	Method               string            `json:"method"`
	Answers              map[string]any    `json:"answers"`
	Result               []float64         `json:"result"`
	Error                *string           `json:"error"`
}

type parityGateCall struct {
	Tool                 string   `json:"tool"`
	Arguments            any      `json:"arguments"`
	InternalDomains      []string `json:"internalDomains"`
	ShareWithoutApproval []string `json:"shareWithoutApproval"`
}

type parityGate struct {
	Name            string            `json:"name"`
	Tool            string            `json:"tool"`
	Arguments       any               `json:"arguments"`
	Settings        map[string]string `json:"settings"`
	InternalDomains []string          `json:"internalDomains"`
	Check           *[2]float64       `json:"check"`
	CheckFails      bool              `json:"checkFails"`
	Decision        *Decision         `json:"decision"`
	CheckCalls      []parityGateCall  `json:"checkCalls"`
	Logged          []string          `json:"logged"`
}

func loadParity(t *testing.T) parityFile {
	t.Helper()
	data, err := os.ReadFile("testdata/parity.json")
	if err != nil {
		t.Fatalf("read parity fixture: %v", err)
	}
	var p parityFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("decode parity fixture: %v", err)
	}
	return p
}

func decodeJSON(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return v
}

// sameJSON compares two decoded JSON values by canonical re-encoding.
func sameJSON(t *testing.T, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("encode got: %v", err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("encode want: %v", err)
	}
	if string(g) != string(w) {
		t.Errorf("got %s, want %s", g, w)
	}
}

func strOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtr(s string) *string { return &s }

func show(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func sortedStrings(in []string) []string {
	slices.Sort(in)
	return in
}

func TestSettingsParity(t *testing.T) {
	p := loadParity(t)
	for _, c := range p.Settings.Parse {
		t.Run("parse/"+c.Name, func(t *testing.T) {
			got := Parse(strOf(c.In))
			if !maps.Equal(got, c.Out) {
				t.Errorf("Parse(%q) = %v, want %v", strOf(c.In), got, c.Out)
			}
		})
	}
	for _, c := range p.Settings.Effective {
		t.Run("effective/"+c.Name, func(t *testing.T) {
			got := Effective(strOf(c.Personal), strOf(c.Space))
			if !maps.Equal(got, c.Out) {
				t.Errorf("Effective = %v, want %v", got, c.Out)
			}
		})
	}
	for _, c := range p.Settings.Allowlist {
		t.Run("allowlist/"+c.Name, func(t *testing.T) {
			sameJSON(t, Allowlist(c.Settings), c.Out)
		})
	}
	for _, c := range p.Settings.WorkFolderID {
		t.Run("workFolderId/"+c.Name, func(t *testing.T) {
			got := WorkFolderID(strOf(c.In))
			if got == nil || c.Out == nil {
				if got != nil || c.Out != nil {
					t.Fatalf("WorkFolderID(%q) = %v, want %v", strOf(c.In), show(got), show(c.Out))
				}
				return
			}
			if *got != *c.Out {
				t.Errorf("WorkFolderID(%q) = %q, want %q", strOf(c.In), *got, *c.Out)
			}
		})
	}
}

func TestContextParity(t *testing.T) {
	p := loadParity(t)
	for _, c := range p.Context.ViewingChannel {
		t.Run("viewingChannel/"+c.Name, func(t *testing.T) {
			got := ViewingChannel(strOf(c.In))
			if (got == nil) != (c.Out == nil) || (got != nil && *got != *c.Out) {
				t.Errorf("ViewingChannel(%q) = %v, want %v", strOf(c.In), show(got), show(c.Out))
			}
		})
	}
	for _, c := range p.Context.Classify {
		t.Run("classify/"+c.Name, func(t *testing.T) {
			if got := Classify(c.ChatID, c.ChatType, c.ChannelInfo); got != c.Out {
				t.Errorf("Classify(%q, %q, %v) = %q, want %q", c.ChatID, c.ChatType, c.ChannelInfo, got, c.Out)
			}
		})
	}
	resolved := map[string]RunContext{}
	for _, c := range p.Context.Resolve {
		t.Run("resolve/"+c.Name, func(t *testing.T) {
			ctx, err := Resolve(c.In.resolveInput())
			if c.Error != "" {
				if err == nil || err.Error() != c.Error {
					t.Fatalf("Resolve error = %v, want %q", err, c.Error)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			resolved[c.Name] = ctx
			sameJSON(t, ctx.ToDict(), c.Out)
		})
	}
	for _, c := range p.Context.WithCanvases {
		t.Run("withCanvases/"+c.Name, func(t *testing.T) {
			ctx, ok := resolved[c.Base]
			if !ok {
				t.Fatalf("resolve case %q did not succeed", c.Base)
			}
			ids := []string{}
			for id := range WithCanvases(ctx, c.Personal, c.Space).ReadableCanvasIDs {
				ids = append(ids, id)
			}
			sameJSON(t, sortedStrings(ids), c.Out)
		})
	}
	for _, c := range p.Context.Section {
		t.Run("section/"+c.Name, func(t *testing.T) {
			if got := Section(c.Markdown, c.Heading); got != c.Out {
				t.Errorf("Section(%q, %q) = %q, want %q", c.Markdown, c.Heading, got, c.Out)
			}
		})
	}
}

func TestJevPayloadParity(t *testing.T) {
	p := loadParity(t)
	for _, c := range p.Jev {
		t.Run(c.Name, func(t *testing.T) {
			var gotBody []byte
			var gotHeader http.Header
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Clone()
				gotBody, _ = io.ReadAll(r.Body)
				answers, err := json.Marshal(map[string]any{"answers": c.Answers})
				if err != nil {
					t.Errorf("encode answers: %v", err)
				}
				_, _ = w.Write(answers)
			}))
			defer server.Close()

			client := Client{Endpoint: server.URL, APIKey: "parity-placeholder"}
			probs, err := client.Check(c.Tool, c.Arguments, c.InternalDomains, c.ShareWithoutApproval)
			if c.Error != nil {
				if err == nil {
					t.Fatalf("Check = %v, want error %q", probs, *c.Error)
				}
				return
			}
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			sameJSON(t, []float64{probs[0], probs[1]}, c.Result)
			sameJSON(t, decodeJSON(t, gotBody), c.Payload)
			if got := gotHeader.Get("Authorization"); got != "Bearer parity-placeholder" {
				t.Errorf("Authorization = %q", got)
			}
			if got := gotHeader.Get("User-Agent"); got != JevUserAgent || got == "Go-http-client/1.1" {
				t.Errorf("User-Agent = %q, want %q (not the Go default)", got, JevUserAgent)
			}
			if got := gotHeader.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q", got)
			}
		})
	}
}

func TestGateParity(t *testing.T) {
	p := loadParity(t)
	for _, c := range p.Gate {
		t.Run(c.Name, func(t *testing.T) {
			calls := []parityGateCall{}
			logged := []string{}
			gate := Gate{
				Domains: c.InternalDomains,
				Nonce:   func() string { return "parity-nonce" },
				Warnf:   func(format string, _ ...any) { logged = append(logged, format) },
				Check: func(tool string, args any, domains, allow []string) ([2]float64, error) {
					calls = append(calls, parityGateCall{Tool: tool, Arguments: args,
						InternalDomains: domains, ShareWithoutApproval: allow})
					if c.CheckFails {
						return [2]float64{}, errors.New("parity: check failed")
					}
					return *c.Check, nil
				},
			}
			got := gate.Decide(c.Tool, c.Arguments, c.Settings)
			switch {
			case c.Decision == nil && got != nil:
				t.Fatalf("Decide = %+v, want nil", got)
			case c.Decision != nil && got == nil:
				t.Fatalf("Decide = nil, want %+v", c.Decision)
			case c.Decision != nil:
				if got.Action != c.Decision.Action || got.Message != c.Decision.Message {
					t.Errorf("Decide = %+v, want action %q message %q", got, c.Decision.Action, c.Decision.Message)
				}
				if got.Action == ActionApprove && got.RuleKey == "" {
					t.Errorf("approval without rule key: %+v", got)
				}
			}
			sameJSON(t, calls, c.CheckCalls)
			sameJSON(t, logged, c.Logged)
		})
	}
}
