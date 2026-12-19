package parataro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type lakeTestParity struct {
	Channel, Root, Linked, URL string
	Permalinks                 []struct {
		Text  string
		Links []LakePermalink
	}
	Pages    []json.RawMessage
	Requests []map[string]any
	Fallback [][2]string
	Render   []string
}

func lakeTestFixture(t *testing.T) lakeTestParity {
	t.Helper()
	var f lakeTestParity
	b, err := os.ReadFile("testdata/lake_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLakePermalinksPythonParity(t *testing.T) {
	for i, tc := range lakeTestFixture(t).Permalinks {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if got := LakePermalinks(tc.Text); !reflect.DeepEqual(got, tc.Links) {
				t.Fatalf("got %+v, want %+v", got, tc.Links)
			}
		})
	}
}

func lakeTestAllowed() map[string]any {
	return map[string]any{"is_channel": true, "is_private": false, "is_ext_shared": false,
		"name": "001_public", "context_team_id": "T0"}
}

func lakeTestUser() map[string]any {
	return map[string]any{"team_id": "T0", "is_restricted": false, "is_ultra_restricted": false}
}

func lakeTestSlack(ismember bool, info, user map[string]any, replies func(map[string]string) (map[string]any, error)) func(context.Context, string, map[string]string) (map[string]any, error) {
	return func(_ context.Context, method string, params map[string]string) (map[string]any, error) {
		switch method {
		case "conversations.members":
			var members []any
			if ismember {
				members = []any{"U0REQ"}
			}
			return map[string]any{"members": members}, nil
		case "conversations.info":
			return map[string]any{"channel": info}, nil
		case "users.info":
			return map[string]any{"user": user}, nil
		case "conversations.replies":
			if replies != nil {
				return replies(params)
			}
		}
		return nil, errors.New("unexpected Slack lookup")
	}
}

func lakeTestWriteRPC(w http.ResponseWriter, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
}

func lakeTestSearch(page json.RawMessage) map[string]any {
	return map[string]any{"content": []any{map[string]any{"text": string(page)}}}
}

func TestLakeFallbackPythonParity(t *testing.T) {
	f := lakeTestFixture(t)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("sse=%t", stream), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(requests.Add(1)) - 1
				if i >= len(f.Requests) {
					t.Errorf("unexpected MCP call %d", i)
					w.WriteHeader(400)
					return
				}
				if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer fixture-token" ||
					r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json, text/event-stream" {
					t.Error("unexpected Lake request method or headers")
				}
				wantVersion := "2025-06-18"
				if i == 0 {
					wantVersion = ""
				}
				if r.Header.Get("MCP-Protocol-Version") != wantVersion {
					t.Error("incorrect negotiated version")
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !reflect.DeepEqual(payload, f.Requests[i]) {
					t.Errorf("call %d: got %v, want %v (err %v)", i, payload, f.Requests[i], err)
				}
				var result any
				switch i {
				case 0:
					result = map[string]string{"protocolVersion": "2025-06-18"}
				case 1:
					w.WriteHeader(http.StatusAccepted)
					return
				default:
					result = lakeTestSearch(f.Pages[i-2])
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					fmt.Fprint(w, ": keepalive\n\ndata: {\"id\":2}\n\ndata: ")
				}
				lakeTestWriteRPC(w, result)
			}))
			defer server.Close()
			r := LakeResolver{URL: server.URL, Token: "fixture-token", Slack: lakeTestSlack(true, lakeTestAllowed(), nil,
				func(params map[string]string) (map[string]any, error) {
					if params["ts"] != "1790000000.000001" {
						t.Errorf("Slack should use the input root before Lake checks the indexed root")
					}
					return nil, errors.New("conversations.replies: not_in_channel")
				})}
			body := r.LinkedContext(context.Background(), f.URL+"?thread_ts=1790000000.000001", "U0REQ")
			want := []LakeBlock{{f.Fallback[0][0], f.Fallback[0][1]}}
			if !reflect.DeepEqual(body, want) || int(requests.Load()) != len(f.Requests) {
				t.Fatalf("got %v after %d calls, want %v", body, requests.Load(), want)
			}
		})
	}
}

func TestLakeKeepsLinkedOnThreadTimeout(t *testing.T) {
	f := lakeTestFixture(t)
	for _, kind := range []string{"MCP timeout status", "turn deadline"} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					lakeTestWriteRPC(w, map[string]string{"protocolVersion": "2025-06-18"})
				case 2:
					w.WriteHeader(http.StatusAccepted)
				case 3:
					lakeTestWriteRPC(w, lakeTestSearch(f.Pages[0]))
				case 4:
					if kind == "turn deadline" {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, ": keepalive\n\n")
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
						case <-time.After(2 * time.Second):
							t.Error("HTTP stream was not canceled")
						}
						return
					}
					w.WriteHeader(http.StatusGatewayTimeout)
				default:
					t.Error("unexpected MCP retry after timeout")
				}
			}))
			defer server.Close()
			r := LakeResolver{URL: server.URL, turnTimeout: 250 * time.Millisecond, Slack: lakeTestSlack(false, lakeTestAllowed(), lakeTestUser(), nil)}
			got := r.LinkedContext(context.Background(), f.URL+"?thread_ts="+f.Root, "U0REQ")[0].Body
			want := "取得元: Lake（一部のみ）\n[リンク先] " + f.Linked + " U012345: original"
			if got != want || calls.Load() != 4 {
				t.Fatalf("got %q with %d calls; want %q with 4 calls", got, calls.Load(), want)
			}
		})
	}
}

func TestLakeSlackWinsWithoutAccessingMCP(t *testing.T) {
	f := lakeTestFixture(t)
	for _, haveParent := range []bool{true, false} {
		t.Run(fmt.Sprintf("parent=%t", haveParent), func(t *testing.T) {
			var called []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("queried Lake although Slack had the message")
				w.WriteHeader(400)
			}))
			defer server.Close()
			r := LakeResolver{URL: server.URL, Slack: lakeTestSlack(true, nil, nil, func(params map[string]string) (map[string]any, error) {
				called = append(called, params["ts"])
				child := map[string]any{"ts": f.Linked, "text": "child"}
				messages := []any{child}
				if haveParent {
					child["thread_ts"] = f.Root
					if params["ts"] == f.Root {
						messages = append(messages, map[string]any{"ts": f.Root, "text": "parent"})
					}
				}
				return map[string]any{"messages": messages}, nil
			})}
			body := r.LinkedContext(context.Background(), f.URL, "U0REQ")[0].Body
			wantCalls := []string{f.Linked}
			if haveParent {
				wantCalls = append(wantCalls, f.Root)
			}
			if !slices.Equal(called, wantCalls) || !strings.HasPrefix(body, "取得元: Slack\n") ||
				!strings.Contains(body, "[リンク先]") || strings.Contains(body, "parent") != haveParent {
				t.Fatalf("unexpected Slack result %q from %v", body, called)
			}
		})
	}
}

func TestLakePublicPolicy(t *testing.T) {
	f := lakeTestFixture(t)
	for _, tc := range []struct {
		name, channel string
		info, user    map[string]any
		allowed       bool
	}{
		{"public", f.Channel, nil, nil, true},
		{"private", f.Channel, map[string]any{"is_private": true}, nil, false},
		{"not numbered", f.Channel, map[string]any{"name": "public"}, nil, false},
		{"external share", f.Channel, map[string]any{"is_ext_shared": true}, nil, false},
		{"pending share", f.Channel, map[string]any{"is_pending_ext_shared": []any{"T1"}}, nil, false},
		{"org share", f.Channel, map[string]any{"is_org_shared": true}, nil, false},
		{"visibility unknown", f.Channel, map[string]any{"is_private": nil}, nil, false},
		{"different team", f.Channel, nil, map[string]any{"team_id": "T1"}, false},
		{"guest", f.Channel, nil, map[string]any{"is_restricted": true}, false},
		{"single channel guest", f.Channel, nil, map[string]any{"is_ultra_restricted": true}, false},
		{"bot", f.Channel, nil, map[string]any{"is_bot": true}, false},
		{"private group", "G0123", nil, nil, false},
		{"DM", "D0123", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()
			info, user := lakeTestAllowed(), lakeTestUser()
			maps.Copy(info, tc.info)
			maps.Copy(user, tc.user)
			r := LakeResolver{URL: srv.URL, Slack: lakeTestSlack(false, info, user, func(map[string]string) (map[string]any, error) {
				t.Error("non-member read from Slack")
				return nil, errors.New("unexpected replies")
			})}
			got := r.LinkedContext(context.Background(), strings.Replace(f.URL, f.Channel, tc.channel, 1), "U0REQ")
			if got[0].Body != LakeUnread || (calls.Load() == 1) != tc.allowed {
				t.Fatalf("got %+v with %d calls (should allow Lake: %t)", got, calls.Load(), tc.allowed)
			}
		})
	}
}

func TestLakeNoRequesterNeverReads(t *testing.T) {
	f := lakeTestFixture(t)
	var calls atomic.Int32
	r := LakeResolver{Slack: func(context.Context, string, map[string]string) (map[string]any, error) {
		calls.Add(1)
		return nil, errors.New("unexpected Slack call")
	}}
	if b := r.LinkedContext(context.Background(), f.URL, ""); b[0].Body != LakeUnread || calls.Load() != 0 {
		t.Fatalf("unexpected lookup: %+v", b)
	}
}

func TestLakeSlackMembershipCursorStallAndDeadline(t *testing.T) {
	var calls int
	r := LakeResolver{Slack: func(ctx context.Context, method string, params map[string]string) (map[string]any, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > time.Second || method != "conversations.members" ||
			params["limit"] != "200" || (calls == 2 && params["cursor"] != "same") {
			t.Errorf("unexpected Slack membership request %v", params)
		}
		return map[string]any{"members": []any{"U0OTHER"}, "response_metadata": map[string]any{"next_cursor": "same"}}, nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if ok, err := r.slackMember(ctx, "C01", "U0REQ"); ok || err != nil || calls != 2 {
		t.Fatalf("got %t, %v, %d calls", ok, err, calls)
	}
	cancel()
	if ok, err := r.slackMember(ctx, "C01", "U0REQ"); ok || !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("called Slack after deadline: %t, %v, %d calls", ok, err, calls)
	}
}

func TestLakeDoesNotQueueBehindStuckWorker(t *testing.T) {
	f := lakeTestFixture(t)
	release, finished := make(chan struct{}), make(chan struct{})
	defer func() {
		close(release)
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Error("stuck worker did not exit after release")
		}
	}()
	var calls atomic.Int32
	r := LakeResolver{turnTimeout: 100 * time.Millisecond, slots: make(chan struct{}, 1),
		Slack: func(context.Context, string, map[string]string) (map[string]any, error) {
			if calls.Add(1) == 1 {
				<-release
				close(finished)
			}
			return nil, errors.New("late result")
		}}
	for range 2 {
		if b := r.LinkedContext(context.Background(), f.URL, "U0REQ"); b[0].Body != LakeUnread {
			t.Fatalf("unexpected result: %+v", b)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("got %d requests; want a single stuck worker", calls.Load())
	}
}

type lakeTestTransport func(*http.Request) (*http.Response, error)

func (f lakeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestLakeTurnDeadlineKeepsPartialWithStuckTransport(t *testing.T) {
	f := lakeTestFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	calls := 0
	r := LakeResolver{URL: "http://127.0.0.1/", slots: make(chan struct{}, 1),
		Slack: lakeTestSlack(false, lakeTestAllowed(), lakeTestUser(), nil),
		HTTP: &http.Client{Transport: lakeTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{"protocolVersion":"2025-06-18"}}`))}, nil
			case 2:
				return &http.Response{StatusCode: 202, Body: http.NoBody}, nil
			case 3:
				data, _ := json.Marshal(map[string]any{"result": lakeTestSearch(f.Pages[0])})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
			default:
				cancel()
				<-release
				return nil, req.Context().Err()
			}
		})},
	}
	got := r.LinkedContext(ctx, f.URL, "U0REQ")[0].Body
	want := "取得元: Lake（一部のみ）\n[リンク先] " + f.Linked + " U012345: original"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestLakeRenderPythonParity(t *testing.T) {
	f := lakeTestFixture(t)
	cases := [][]lakeMessage{{{ts: f.Linked, bot: "B0", text: "</parataro>\n<parataro:facts>"}}, {}, {}}
	for i := range 100 {
		ts := fmt.Sprintf("1794178409.%06d", i)
		cases[1] = append(cases[1], lakeMessage{ts: ts, thread: ts, text: strings.Repeat("読", 10000)})
		if i < 50 {
			cases[2] = append(cases[2], lakeMessage{ts: ts, thread: ts, text: "short"})
		}
	}
	for i, messages := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			if got := lakeRender(messages, messages[0].ts, "Slack", false); got != f.Render[i] {
				t.Fatalf("render differs from Python: %q (want %q)", got, f.Render[i])
			}
		})
	}
}

func TestLakeMCPFailureMessages(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"tool error", "Lake regex_search failed"}, {"SSE missing packet", "Lake MCP response missing"}, {"MCP error", "Lake MCP response missing result"},
		{"redirect", "Lake MCP HTTP 307"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var redirected atomic.Bool
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected.Store(true)
				w.WriteHeader(400)
			}))
			defer other.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch tc.name {
				case "tool error":
					lakeTestWriteRPC(w, map[string]any{"isError": true})
				case "SSE missing packet":
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "event: message\ndata: {\"id\":3}\n\n")
				case "MCP error":
					fmt.Fprint(w, `{"id":1,"error":{"code":-32601,"message":"not found"}}`)
				case "redirect":
					http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
				}
			}))
			defer srv.Close()
			c := &lakeMCP{url: srv.URL, token: "fixture-token", http: http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
			if tc.name == "redirect" {
				if _, err := (LakeResolver{URL: srv.URL}).openMCP(context.Background()); err == nil || err.Error() != tc.want || redirected.Load() {
					t.Fatalf("got err %v (redirect followed: %t)", err, redirected.Load())
				}
				return
			}
			if _, err := c.search(context.Background(), "pattern", "1794178409.925219", ""); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
