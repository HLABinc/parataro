package parataro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func slackFixture(t *testing.T, filename string, out any) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + filename)
	if err == nil {
		err = json.Unmarshal(data, out)
	}
	if err != nil {
		t.Fatal(err)
	}
}

type slackTestTransport func(*http.Request) (*http.Response, error)

func (f slackTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Route logical Slack URLs only to the local httptest server. In particular,
// this never extends the production allowlist to localhost for tests.
func slackTestClient(t *testing.T, handler http.HandlerFunc, inspect func(*http.Request)) *SlackClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	local, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = slackTestTransport(func(r *http.Request) (*http.Response, error) {
		if inspect != nil {
			inspect(r)
		}
		clone := r.Clone(r.Context())
		clone.Host = r.URL.Host
		clone.URL.Host, clone.URL.Scheme = local.Host, local.Scheme
		return transport.RoundTrip(clone)
	})
	return &SlackClient{BaseURL: srv.URL + "/api", Token: "fixture-token", HTTP: client}
}

// Replays requests, fake responses and retry waits captured from slack.py.
func TestSlackParity(t *testing.T) {
	var fixture struct {
		Cases []struct {
			Name, Op, Error string
			Args            []any
			Out             any
			Options         map[string]any
			Deadline        *float64
			SkipToken       bool `json:"skip_token"`
			Delays          []float64
			Responses       []struct {
				Status  int
				Headers map[string]string
				Body    json.RawMessage
				Text    string
			}
			Requests []struct {
				URL, Method, Type, UA, Auth string
				Data                        any
				Timeout                     float64
			}
		}
	}
	slackFixture(t, "slack_parity.json", &fixture)
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var count atomic.Int32
			var seenURLs []string
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				i := int(count.Add(1)) - 1
				if i >= len(c.Responses) || i >= len(c.Requests) {
					t.Errorf("unexpected request #%d %s", i, r.URL)
					w.WriteHeader(500)
					return
				}
				want := c.Requests[i]
				if r.Method != want.Method || r.Header.Get("Authorization") != want.Auth || r.UserAgent() != want.UA || r.Header.Get("Content-Type") != want.Type {
					t.Errorf("request %d: incorrect method or headers", i)
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				switch want.Type {
				case "application/json; charset=utf-8":
					var got any
					if err := json.Unmarshal(raw, &got); err != nil {
						t.Error(err)
					} else {
						sameJSON(t, got, want.Data)
					}
				case "application/x-www-form-urlencoded":
					gotForm, err := url.ParseQuery(string(raw))
					wantForm, _ := url.ParseQuery(want.Data.(string))
					if err != nil || gotForm.Encode() != wantForm.Encode() {
						t.Errorf("form = %q, want %q", raw, want.Data)
					}
				default:
					if string(raw) != want.Data {
						t.Errorf("body = %q, want %q", raw, want.Data)
					}
				}
				resp := c.Responses[i]
				for k, v := range resp.Headers {
					w.Header().Set(k, v)
				}
				if resp.Status != 0 {
					w.WriteHeader(resp.Status)
				}
				if resp.Body != nil {
					_, _ = w.Write(resp.Body)
				} else {
					_, _ = io.WriteString(w, resp.Text)
				}
			}, func(r *http.Request) {
				if len(seenURLs) < len(c.Requests) {
					want := c.Requests[len(seenURLs)]
					deadline, ok := r.Context().Deadline()
					if elapsed := time.Until(deadline).Seconds(); !ok || elapsed > want.Timeout+.01 || elapsed < want.Timeout-.5 {
						t.Errorf("deadline remaining = %.3fs, want about %.3fs", elapsed, want.Timeout)
					}
				}
				seenURLs = append(seenURLs, r.URL.String())
			})
			if c.SkipToken {
				client.Token = ""
			}
			delays := []float64{}
			client.slackWait = func(_ context.Context, d time.Duration) error {
				delays = append(delays, d.Seconds())
				return nil
			}
			ctx := context.Background()
			if c.Deadline != nil {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Duration(*c.Deadline*float64(time.Second)))
				defer cancel()
			}
			var got any
			var err error
			arg := func(i int) string { return c.Args[i].(string) }
			limit, _ := c.Options["limit"].(float64)
			switch c.Op {
			case "call":
				form, _ := c.Options["form"].(bool)
				delete(c.Options, "form")
				got, err = client.Call(ctx, arg(0), c.Options, SlackCallOptions{Form: form})
			case "channel_info":
				got, err = client.ChannelInfo(ctx, arg(0))
			case "user_email":
				got, err = client.UserEmail(ctx, arg(0))
			case "members":
				got, err = client.Members(ctx, arg(0))
			case "is_member":
				got, err = client.IsMember(ctx, arg(0), arg(1))
			case "workspace_humans":
				got, err = client.WorkspaceHumans(ctx)
			case "history_since":
				got, err = client.HistorySince(ctx, arg(0), arg(1), int(limit))
			case "replies":
				got, err = client.Replies(ctx, arg(0), arg(1), int(limit))
			case "replies_page":
				cursor := c.Options["cursor"].(string)
				retries := int(c.Options["retries"].(float64))
				options := SlackCallOptions{Retries: &retries, Timeout: time.Duration(c.Options["timeout"].(float64)) * time.Second}
				got, err = client.RepliesPage(ctx, arg(0), arg(1), int(limit), &cursor, options)
			case "canvas_content":
				got, err = client.CanvasContent(ctx, arg(0))
			case "file_info":
				got, err = client.FileInfo(ctx, arg(0))
			case "file_meta":
				got, err = client.FileMeta(ctx, arg(0))
			case "download":
				var data []byte
				data, err = client.Download(ctx, arg(0), int(c.Args[1].(float64)))
				got = string(data)
			default:
				t.Fatalf("unknown op %q", c.Op)
			}
			if c.Error != "" {
				if err == nil || err.Error() != c.Error {
					t.Errorf("error = %v, want %q", err, c.Error)
				}
			} else if err != nil {
				t.Error(err)
			} else {
				sameJSON(t, got, c.Out)
			}
			if len(seenURLs) != len(c.Requests) || int(count.Load()) != len(c.Requests) {
				t.Fatalf("requests = %v, want %d", seenURLs, len(c.Requests))
			}
			for i, u := range seenURLs {
				want := c.Requests[i].URL
				if c.Op == "download" {
					if u != want {
						t.Errorf("URL = %q, want %q", u, want)
					}
				} else if u != strings.Replace(want, SlackAPIBaseURL, client.BaseURL, 1) {
					t.Errorf("API URL = %q, want API method %q", u, want)
				}
			}
			if !slices.Equal(delays, c.Delays) {
				t.Errorf("retry delays = %v, want %v", delays, c.Delays)
			}
		})
	}
}

func TestSlackCache(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		load           func(*SlackClient) (any, error)
		want           any
		cached         bool
	}{
		{"channel", `{"ok":true,"channel":{"id":"C1"}}`, func(c *SlackClient) (any, error) { return c.ChannelInfo(context.Background(), "C1") }, map[string]any{"id": "C1"}, true},
		{"negative email", `{"ok":false,"error":"missing_scope"}`, func(c *SlackClient) (any, error) { return c.UserEmail(context.Background(), "U1") }, nil, true},
		{"failed channel lookup", `{"ok":false,"error":"channel_not_found"}`, func(c *SlackClient) (any, error) { return c.ChannelInfo(context.Background(), "C1") }, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, tc.response)
			}, nil)
			now := time.Unix(1000, 0)
			client.slackNow = func() time.Time { return now }
			for _, delta := range []time.Duration{0, 299 * time.Second, time.Second} {
				now = now.Add(delta)
				got, err := tc.load(client)
				if (err == nil) != tc.cached {
					t.Errorf("lookup error = %v", err)
				}
				sameJSON(t, got, tc.want)
			}
			want := int32(3)
			if tc.cached {
				want = 2
			}
			if got := calls.Load(); got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
		})
	}
}

func TestSlackAPIErrorSafety(t *testing.T) {
	for _, tc := range []struct{ name, body, redirect, want string }{
		{"refuses cross-origin redirect", "", "https://outside.example.test/to", "auth.test: http_302"},
		{"invalid JSON", `{"ok":true} trailing`, "", "invalid Slack JSON response"},
		{"redacts API error echo", `{"ok":false,"error":"fixture-token"}`, "", "auth.test: [redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.redirect != "" {
					w.Header().Set("Location", tc.redirect)
					w.WriteHeader(302)
					return
				}
				_, _ = io.WriteString(w, tc.body)
			}, func(r *http.Request) {
				if r.URL.Host == "outside.example.test" {
					t.Error("made an out-of-origin request")
				}
			})
			_, err := client.Call(context.Background(), "auth.test", nil, SlackCallOptions{})
			if err == nil || err.Error() != tc.want {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
	client := &SlackClient{Token: "fixture-token", HTTP: &http.Client{Transport: slackTestTransport(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("temporary error with sensitive headers: %v", r.Header)
	})}}
	_, err := client.Call(context.Background(), "auth.test", nil, SlackCallOptions{})
	var se *SlackError
	if err == nil || strings.Contains(err.Error(), client.Token) || errors.As(err, &se) {
		t.Error("transport failure should be a redacted non-SlackError")
	}
}

func TestUploadExternalHostValidation(t *testing.T) {
	for _, tc := range []struct {
		name, rawURL, want string
	}{
		{"insecure http", "http://files.slack.com/upload/v1/x", "upload: blocked_host"},
		{"non-Slack host", "https://evil.example/upload", "upload: blocked_host"},
		{"userinfo", "https://user:pass@files.slack.com/upload/v1/x", "upload: blocked_host"},
		{"suffix lookalike", "https://slack.com.evil.example/upload", "upload: blocked_host"},
		{"invalid URL", "://bad", "upload: blocked_host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}, nil)
			err := client.UploadExternal(context.Background(), tc.rawURL, []byte("secret"))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("requests = %d, want 0", n)
			}
		})
	}
}

func TestUploadExternalRejectsRedirect(t *testing.T) {
	var requests, evilRequests atomic.Int32
	var bytesSent atomic.Int64
	client := slackTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		bytesSent.Add(n)
		w.Header().Set("Location", "https://evil.example/upload")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}, func(r *http.Request) {
		if r.URL.Host == "evil.example" {
			evilRequests.Add(1)
		}
	})
	data := []byte("secret")
	err := client.UploadExternal(context.Background(), "https://files.slack.com/upload/v1/x", data)
	if err == nil {
		t.Fatal("UploadExternal succeeded on redirect, want error")
	}
	if requests.Load() != 1 || evilRequests.Load() != 0 {
		t.Errorf("requests = %d (evil %d), want 1 total and 0 to evil host", requests.Load(), evilRequests.Load())
	}
	if bytesSent.Load() != int64(len(data)) {
		t.Errorf("bytes sent = %d, want %d (0 to evil host)", bytesSent.Load(), len(data))
	}
}
