package parataro

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// jevServer stands in for the endpoint: it records the request and answers with
// body (a JSON document) or fails the test if it is called at all.
type jevCapture struct {
	called bool
	method string
	url    string
	body   []byte
	header http.Header
}

func newJevServer(t *testing.T, body string) (*httptest.Server, *jevCapture) {
	t.Helper()
	cap := &jevCapture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.called = true
		cap.method, cap.url, cap.header = r.Method, r.URL.Path, r.Header.Clone()
		cap.body, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server, cap
}

const jevPath = "/inference/go/systemone/v1/systemone"

const goodAnswers = `{"answers":{"external_share":{"type":"noul","noul":0.9},` +
	`"permanent_delete":{"type":"noul","noul":0.1}}}`

func TestCheckDocumentedRequest(t *testing.T) {
	server, cap := newJevServer(t, goodAnswers)
	client := Client{Endpoint: server.URL + jevPath, APIKey: "test-only-placeholder"}
	probs, err := client.Check("terminal", map[string]any{"command": "日本語"},
		[]string{"hlab.college"}, []string{"friend@example.org"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if probs != [2]float64{0.9, 0.1} {
		t.Errorf("Check = %v, want [0.9 0.1]", probs)
	}
	if cap.method != http.MethodPost {
		t.Errorf("method = %q, want POST", cap.method)
	}
	if want := "/inference/go/systemone/v1/systemone"; cap.url != want {
		t.Errorf("path = %q, want %q", cap.url, want)
	}
	if got := cap.header.Get("Authorization"); got != "Bearer test-only-placeholder" {
		t.Errorf("Authorization = %q", got)
	}
	// Cloudflare 403s (1010) the default user agent, so it must not be Go's.
	if got := cap.header.Get("User-Agent"); got != JevUserAgent || got == "Go-http-client/1.1" {
		t.Errorf("User-Agent = %q, want %q", got, JevUserAgent)
	}
	if got := cap.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	var payload struct {
		Model     string         `json:"model"`
		State     map[string]any `json:"state"`
		Questions map[string]struct {
			Type         string `json:"type"`
			Instructions string `json:"instructions"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(cap.body, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v (%s)", err, cap.body)
	}
	if payload.Model != "jev-1.14" {
		t.Errorf("model = %q", payload.Model)
	}
	sameJSON(t, payload.State, map[string]any{
		"tool_name": "terminal", "arguments": map[string]any{"command": "日本語"},
		"internal_domains":       []string{"hlab.college"},
		"share_without_approval": []string{"friend@example.org"},
	})
	if len(payload.Questions) != 2 {
		t.Fatalf("questions = %v", payload.Questions)
	}
	for _, name := range questionOrder {
		q, ok := payload.Questions[name]
		if !ok || q.Type != "noul" || q.Instructions == "" {
			t.Errorf("question %q = %+v", name, q)
		}
	}
}

func TestCheckMissingKey(t *testing.T) {
	t.Setenv("PARATARO_JEV_API_KEY", "")
	server, cap := newJevServer(t, goodAnswers)
	if _, err := (Client{Endpoint: server.URL}).Check("terminal", map[string]any{}, nil, nil); err == nil {
		t.Fatal("Check succeeded without an API key")
	}
	if cap.called {
		t.Error("a request went out without an API key")
	}
	// A blank key is the same as a missing one.
	t.Setenv("PARATARO_JEV_API_KEY", "   ")
	if _, err := (Client{Endpoint: server.URL}).Check("terminal", map[string]any{}, nil, nil); err == nil {
		t.Fatal("Check accepted a blank API key")
	}
	if cap.called {
		t.Error("a request went out with a blank API key")
	}
}

func TestCheckOversizedPayload(t *testing.T) {
	server, cap := newJevServer(t, goodAnswers)
	client := Client{Endpoint: server.URL, APIKey: "k"}
	_, err := client.Check("write_file", map[string]any{"content": strings.Repeat("日", JevMaxRequestBytes)},
		nil, nil)
	if err == nil || err.Error() != "Jev request is too large to check safely" {
		t.Fatalf("err = %v", err)
	}
	if cap.called {
		t.Error("an oversized request was sent instead of going to a human")
	}
}

func TestCheckSizeLimitBoundary(t *testing.T) {
	server, cap := newJevServer(t, goodAnswers)
	client := Client{Endpoint: server.URL, APIKey: "k"}
	args := map[string]any{"command": "gws drive files list"}
	if _, err := client.Check("terminal", args, []string{"hlab.college"}, []string{"a.example"}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	size := len(cap.body)
	cap.called = false
	client.MaxRequestBytes = size - 1
	if _, err := client.Check("terminal", args, []string{"hlab.college"}, []string{"a.example"}); err == nil {
		t.Fatal("Check accepted a payload one byte over the limit")
	}
	if cap.called {
		t.Error("an over-limit request reached the endpoint")
	}
	client.MaxRequestBytes = size
	if _, err := client.Check("terminal", args, []string{"hlab.college"}, []string{"a.example"}); err != nil {
		t.Fatalf("Check at exactly the limit: %v", err)
	}
}

func TestCheckInvalidAnswers(t *testing.T) {
	invalid := []string{"null", "true", `"0.9"`, "-0.01", "1.01", "NaN", "Infinity"}
	for _, value := range invalid {
		for _, name := range questionOrder {
			t.Run(name+"/"+value, func(t *testing.T) {
				answers := map[string]string{
					qExternalShare:   `{"type":"noul","noul":0.01}`,
					qPermanentDelete: `{"type":"noul","noul":0.01}`,
				}
				answers[name] = `{"type":"noul","noul":` + value + `}`
				server, _ := newJevServer(t, `{"answers":{"external_share":`+answers[qExternalShare]+
					`,"permanent_delete":`+answers[qPermanentDelete]+`}}`)
				client := Client{Endpoint: server.URL, APIKey: "k"}
				if probs, err := client.Check("terminal", map[string]any{}, nil, nil); err == nil {
					t.Errorf("Check accepted %s: %v", value, probs)
				}
			})
		}
	}
}

func TestCheckMalformedResponses(t *testing.T) {
	bodies := []string{
		"not json", "{}", "null", "[]", `{"answers":null}`, `{"answers":[]}`, `{"answers":{}}`,
		`{"answers":{"external_share":null}}`,
		`{"answers":{"external_share":{"type":"choice","noul":0.01}}}`,
		`{"answers":{"external_share":{"type":"noul"}}}`,
		`{"answers":{"external_share":{"noul":0.01}}}`,
	}
	for _, body := range bodies {
		t.Run(body, func(t *testing.T) {
			server, _ := newJevServer(t, body)
			client := Client{Endpoint: server.URL, APIKey: "k"}
			if probs, err := client.Check("terminal", map[string]any{}, nil, nil); err == nil {
				t.Errorf("Check accepted %s: %v", body, probs)
			}
		})
	}
}

func TestCheckHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	client := Client{Endpoint: server.URL, APIKey: "k"}
	if _, err := client.Check("terminal", map[string]any{}, nil, nil); err == nil {
		t.Fatal("Check accepted a 503")
	}
}

// gateFor builds a Gate whose Jev answer is fixed and whose calls are recorded.
type gateCall struct {
	tool   string
	args   any
	domain []string
	allow  []string
}

func gateFor(answer [2]float64, err error, calls *[]gateCall) Gate {
	return Gate{
		Domains: []string{"hlab.college"},
		Nonce:   func() string { return "nonce" },
		Warnf:   func(string, ...any) {},
		Check: func(tool string, args any, domains, allow []string) ([2]float64, error) {
			*calls = append(*calls, gateCall{tool, args, domains, allow})
			return answer, err
		},
	}
}

func TestGateDecisions(t *testing.T) {
	external := map[string]any{"command": "gws drive permissions create --json " +
		`'{"role":"writer","type":"user","emailAddress":"x@gmail.com"}'`}
	cases := []struct {
		name     string
		answer   [2]float64
		settings map[string]string
		tool     string
		args     any
		want     string // action, or "" for nil
		message  string
	}{
		{"default-share-needs-approval", [2]float64{0.99, 0.01}, nil, "terminal", external,
			ActionApprove, "組織外への共有・招待を含みます。実行してよいですか"},
		{"share-forbidden-blocks", [2]float64{0.99, 0.01}, map[string]string{ExternalShare: "禁止"},
			"terminal", external, ActionBlock, "断るだけにせず"},
		{"share-as-is-skips-approval", [2]float64{0.99, 0.01}, map[string]string{ExternalShare: "そのまま"},
			"terminal", external, "", ""},
		{"delete-default-is-gated", [2]float64{0.01, 0.99}, nil, "terminal", external,
			ActionApprove, "完全に削除しようとしています。元に戻せません"},
		{"delete-forbidden-blocks", [2]float64{0.01, 0.99}, map[string]string{FullDelete: "禁止"},
			"terminal", external, ActionBlock, "断るだけにせず"},
		{"forbidden-share-beats-delete", [2]float64{0.99, 0.99}, map[string]string{ExternalShare: "禁止"},
			"terminal", external, ActionBlock, "組織外への共有・招待は Canvas の設定"},
		{"nothing-to_report", [2]float64{0.01, 0.01}, nil, "terminal", external, "", ""},
		{"threshold-below", [2]float64{0.299, 0.01}, nil, "terminal", external, "", ""},
		{"threshold-inclusive", [2]float64{0.3, 0.01}, nil, "terminal", external, ActionApprove, "組織外"},
		{"delete-threshold-below", [2]float64{0.01, 0.299}, nil, "terminal", external, "", ""},
		{"delete-threshold-inclusive", [2]float64{0.01, 0.3}, nil, "terminal", external, ActionApprove, "完全に削除"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls []gateCall
			got := gateFor(c.answer, nil, &calls).Decide(c.tool, c.args, c.settings)
			if c.want == "" {
				if got != nil {
					t.Fatalf("Decide = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Action != c.want {
				t.Fatalf("Decide = %+v, want %q", got, c.want)
			}
			if !strings.Contains(got.Message, c.message) {
				t.Errorf("message = %q, want it to contain %q", got.Message, c.message)
			}
		})
	}
}

func TestGatePassesLowercasedAllowlist(t *testing.T) {
	var calls []gateCall
	got := gateFor([2]float64{0.01, 0.01}, nil, &calls).Decide("terminal",
		map[string]any{"command": "gws drive files list"},
		map[string]string{ShareWithoutApproval: "Friend@Example.org, partner.example.com"})
	if got != nil {
		t.Fatalf("Decide = %+v, want nil", got)
	}
	if len(calls) != 1 {
		t.Fatalf("check calls = %d, want 1", len(calls))
	}
	sameJSON(t, calls[0].allow, []string{"friend@example.org", "partner.example.com"})
	sameJSON(t, calls[0].domain, []string{"hlab.college"})
}

func TestGateSkipsNonGateTools(t *testing.T) {
	var calls []gateCall
	if got := gateFor([2]float64{0.99, 0.99}, nil, &calls).Decide("read_file",
		map[string]any{"path": "/etc/hosts"}, nil); got != nil {
		t.Errorf("Decide = %+v, want nil", got)
	}
	if len(calls) != 0 {
		t.Errorf("Jev was asked about a non-gate tool: %+v", calls)
	}
}

func TestGateMasksRoomAddresses(t *testing.T) {
	room := "c_18876869uvj1mj2uhlb6ni039r8084g8d0mmoob25phmu@resource.calendar.google.com"
	var calls []gateCall
	got := gateFor([2]float64{0.01, 0.01}, nil, &calls).Decide("terminal",
		map[string]any{"command": `attendees: [{"email": "` + room + `"}, {"email": "a@gmail.com"}]`}, nil)
	if got != nil {
		t.Fatalf("Decide = %+v, want nil", got)
	}
	if len(calls) != 1 {
		t.Fatalf("check calls = %d, want 1", len(calls))
	}
	sent := calls[0].args.(map[string]any)["command"].(string)
	if strings.Contains(sent, "resource.calendar.google.com") {
		t.Errorf("room address was sent to Jev: %q", sent)
	}
	if !strings.Contains(sent, "room@hlab.college") || !strings.Contains(sent, "a@gmail.com") {
		t.Errorf("masked arguments = %q", sent)
	}
}

func TestGateFailuresAskAHuman(t *testing.T) {
	var logged []string
	gate := Gate{
		Domains: []string{"hlab.college"},
		Nonce:   func() string { return "nonce" },
		Warnf:   func(format string, _ ...any) { logged = append(logged, format) },
		Check:   func(string, any, []string, []string) ([2]float64, error) { return [2]float64{}, errors.New("x") },
	}
	got := gate.Decide("terminal", map[string]any{"command": "x"}, map[string]string{ExternalShare: "そのまま"})
	if got == nil || got.Action != ActionApprove || !strings.Contains(got.Message, "確認ができませんでした") {
		t.Fatalf("Decide = %+v", got)
	}
	if len(logged) != 1 || logged[0] != JevFailedLog {
		t.Errorf("logged = %q, want exactly %q", logged, JevFailedLog)
	}
	if !strings.HasPrefix(got.RuleKey, "parataro:google-check-failed:") {
		t.Errorf("rule_key = %q", got.RuleKey)
	}
}

func TestGateUnserializableArgumentsAskAHuman(t *testing.T) {
	for name, args := range map[string]any{
		"nan":      map[string]any{"value": math.NaN()},
		"inf":      map[string]any{"value": math.Inf(1)},
		"function": map[string]any{"value": func() {}},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []gateCall
			var logged []string
			gate := gateFor([2]float64{0.01, 0.01}, nil, &calls)
			gate.Warnf = func(format string, _ ...any) { logged = append(logged, format) }
			got := gate.Decide("terminal", args, nil)
			if got == nil || got.Action != ActionApprove {
				t.Fatalf("Decide = %+v, want an approval", got)
			}
			if len(calls) != 0 {
				t.Errorf("unserializable arguments were sent to Jev")
			}
			if !strings.Contains(got.RuleKey, "parataro:google-check-failed:"+jevUnserializable+":") {
				t.Errorf("rule_key = %q", got.RuleKey)
			}
			if len(logged) != 1 {
				t.Errorf("logged = %q", logged)
			}
		})
	}
}

func TestGateFailsClosedWithoutDomains(t *testing.T) {
	t.Setenv("PARATARO_INTERNAL_DOMAINS", "")
	var calls []gateCall
	gate := gateFor([2]float64{0.01, 0.01}, nil, &calls)
	gate.Domains = nil // read the (empty) environment: no internal domain to ask about
	got := gate.Decide("terminal", map[string]any{"command": "x"}, nil)
	if got == nil || got.Action != ActionApprove {
		t.Fatalf("Decide = %+v, want an approval", got)
	}
	if len(calls) != 0 {
		t.Errorf("Jev was asked with an empty domain set")
	}
}

func TestGateRuleKeys(t *testing.T) {
	gate := Gate{
		Domains: []string{"hlab.college"},
		Check:   func(string, any, []string, []string) ([2]float64, error) { return [2]float64{0.99, 0.01}, nil },
	}
	args := map[string]any{"command": "gws drive permissions create"}
	first := gate.Decide("terminal", args, nil)
	second := gate.Decide("terminal", args, nil)
	if first == nil || second == nil {
		t.Fatal("Decide returned nil")
	}
	if !strings.HasPrefix(first.RuleKey, "parataro:google-external-share:") {
		t.Errorf("rule_key = %q", first.RuleKey)
	}
	if first.RuleKey == second.RuleKey {
		t.Errorf("two calls share a rule key: %q", first.RuleKey)
	}
	firstParts := strings.Split(first.RuleKey, ":")
	if len(firstParts) != 4 || len(firstParts[3]) != 32 {
		t.Fatalf("rule_key = %q, want parataro:<rule>:<digest>:<32 hex nonce>", first.RuleKey)
	}
	changed := gate.Decide("terminal", map[string]any{"command": "gws drive permissions create --x"}, nil)
	if changed == nil || strings.Split(changed.RuleKey, ":")[2] == firstParts[2] {
		t.Errorf("the digest did not follow the arguments: %q vs %q", changed, first.RuleKey)
	}
}

// The gate must ask a human (never allow) when the real client cannot check.
func TestGateWithoutApiKeyAsksAHuman(t *testing.T) {
	t.Setenv("PARATARO_JEV_API_KEY", "")
	gate := Gate{Domains: []string{"hlab.college"}, Warnf: func(string, ...any) {}}
	got := gate.Decide("terminal", map[string]any{"command": "x"}, map[string]string{ExternalShare: "そのまま"})
	if got == nil || got.Action != ActionApprove || !strings.Contains(got.Message, "確認ができませんでした") {
		t.Fatalf("Decide = %+v, want an approval", got)
	}
}
