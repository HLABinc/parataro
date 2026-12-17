package parataro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SlackAPIBaseURL = "https://slack.com/api"
	// API calls used urllib's default on the pinned Hermes Python runtime.
	SlackAPIUserAgent      = "Python-urllib/3.14"
	SlackDownloadUserAgent = "parataro/1.0"
	slackCacheTTL          = 5 * time.Minute
)

// SlackError is a Web API or download rejection. Transport and decoding
// failures are separate errors, as in the Python plugin.
type SlackError struct {
	Method string
	Code   string
}

func (e *SlackError) Error() string { return e.Method + ": " + e.Code }

// SlackCallOptions defaults to JSON, a 20s timeout per attempt and two retries
// on rate limits. A non-nil Retries pointing to zero disables retries.
type SlackCallOptions struct {
	Form    bool
	Timeout time.Duration
	Retries *int
}

// SlackClient owns a cache per token. Set its configuration before using it
// and do not copy it after first use. HTTP is optional (uses the default transport).
type SlackClient struct {
	BaseURL string // includes the API prefix; defaults to SlackAPIBaseURL
	Token   string // supplied by the caller, never read from the environment
	HTTP    *http.Client

	slackMu    sync.Mutex
	slackCache map[string]slackCacheEntry
	slackNow   func() time.Time
	slackWait  func(context.Context, time.Duration) error
}

type slackCacheEntry struct {
	at   time.Time
	data map[string]any
}

var slackMethodRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$`)

// Call POSTs to the Web API. Nil params are omitted; form methods use scalar
// params and JSON methods also accept nested params.
func (s *SlackClient) Call(ctx context.Context, method string, params map[string]any, options SlackCallOptions) (map[string]any, error) {
	if !slackMethodRE.MatchString(method) {
		return nil, errors.New("invalid Slack method")
	}
	if s.Token == "" {
		return nil, &SlackError{method, "no_token"}
	}
	base := s.BaseURL
	if base == "" {
		base = SlackAPIBaseURL
	}
	endpoint := strings.TrimRight(base, "/") + "/" + method
	data, contentType, err := slackEncodeParams(params, options.Form)
	if err != nil {
		return nil, err
	}
	timeout, retries := options.Timeout, 2
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	if options.Retries != nil {
		retries = *options.Retries
	}
	client := s.slackHTTP(timeout, slackAPIRedirect)
	for attempt := 0; attempt <= retries; attempt++ {
		req, err := s.slackRequest(ctx, http.MethodPost, endpoint, SlackAPIUserAgent, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		resp, err := client.Do(req)
		if err != nil {
			return nil, slackIOError(ctx, err)
		}
		delay := 2 * time.Second
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			if resp.StatusCode != http.StatusTooManyRequests || attempt == retries {
				return nil, &SlackError{method, fmt.Sprintf("http_%d", resp.StatusCode)}
			}
			if values := resp.Header.Values("Retry-After"); len(values) > 0 {
				seconds, err := strconv.ParseInt(strings.TrimSpace(values[0]), 10, 64)
				if err != nil || seconds < 0 || seconds > int64((1<<63-1)/time.Second) {
					return nil, errors.New("invalid Slack Retry-After")
				}
				delay = time.Duration(seconds) * time.Second
			}
		} else {
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return nil, slackIOError(ctx, err)
			}
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil || body == nil {
				return nil, errors.New("invalid Slack JSON response")
			}
			if truthy(body["ok"]) {
				return body, nil
			}
			code := slackText(body["error"])
			if code != "ratelimited" || attempt == retries {
				return nil, &SlackError{method, strings.ReplaceAll(code, s.Token, "[redacted]")}
			}
		}
		if err := s.slackRetryWait(ctx, delay); err != nil {
			return nil, err
		}
	}
	return nil, &SlackError{method, "ratelimited"}
}

func slackEncodeParams(params map[string]any, form bool) ([]byte, string, error) {
	values := make(url.Values)
	body := make(map[string]any, len(params))
	for k, value := range params {
		v := reflect.ValueOf(value)
		for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
			v = v.Elem()
		}
		if !v.IsValid() || ((v.Kind() == reflect.Map || v.Kind() == reflect.Slice) && v.IsNil()) {
			continue
		}
		if form {
			values.Set(k, slackText(v.Interface()))
		} else {
			body[k] = v.Interface()
		}
	}
	if form {
		return []byte(values.Encode()), "application/x-www-form-urlencoded", nil
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, "", errors.New("invalid Slack request params")
	}
	return data, "application/json; charset=utf-8", nil
}

func slackText(v any) string {
	switch v {
	case nil:
		return "None"
	case true:
		return "True"
	case false:
		return "False"
	}
	return fmt.Sprint(v)
}

func (s *SlackClient) slackHTTP(timeout time.Duration, redirect func(*http.Request, []*http.Request) error) http.Client {
	var client http.Client
	if s.HTTP != nil {
		client = *s.HTTP
	}
	client.Timeout = timeout
	client.CheckRedirect = redirect
	return client
}

func slackAPIRedirect(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	// Unlike urllib, never forward an API bearer across origins.
	if !strings.EqualFold(req.URL.Host, first.Host) || req.URL.Scheme != first.Scheme || req.URL.User != nil || len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	status := req.Response.StatusCode
	if via[len(via)-1].Method == http.MethodPost {
		if status != 301 && status != 302 && status != 303 {
			return http.ErrUseLastResponse // urllib redirects a POST only on 301/302/303
		}
		req.Header.Del("Content-Type")
	}
	var repeats int
	for _, prev := range via {
		if prev.URL.String() == req.URL.String() {
			repeats++
		}
	}
	if repeats >= 4 {
		return http.ErrUseLastResponse
	}
	return nil
}

func (s *SlackClient) slackRequest(ctx context.Context, method, endpoint, agent string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errors.New("invalid Slack request URL")
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("User-Agent", agent)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

// Don't return transport errors verbatim: URLs can contain private file data,
// and injected transports may include headers in their errors.
func slackIOError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return fmt.Errorf("Slack request: %w", context.DeadlineExceeded)
	}
	return errors.New("Slack request failed")
}

func (s *SlackClient) slackRetryWait(ctx context.Context, delay time.Duration) error {
	if s.slackWait != nil {
		return s.slackWait(ctx, delay)
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SlackClient) slackTime() time.Time {
	if s.slackNow != nil {
		return s.slackNow()
	}
	return time.Now()
}

func (s *SlackClient) slackCached(key string) (map[string]any, bool) {
	s.slackMu.Lock()
	defer s.slackMu.Unlock()
	e, ok := s.slackCache[key]
	return e.data, ok && s.slackTime().Sub(e.at) < slackCacheTTL
}

func (s *SlackClient) slackRemember(key string, data map[string]any) {
	s.slackMu.Lock()
	defer s.slackMu.Unlock()
	if s.slackCache == nil {
		s.slackCache = make(map[string]slackCacheEntry)
	}
	s.slackCache[key] = slackCacheEntry{s.slackTime(), data}
}

// ChannelInfo caches a successful conversation lookup for five minutes. Treat
// the returned map as read-only because cache hits share it.
func (s *SlackClient) ChannelInfo(ctx context.Context, channel string) (map[string]any, error) {
	if hit, ok := s.slackCached(channel); ok {
		return hit, nil
	}
	r, err := s.Call(ctx, "conversations.info", map[string]any{"channel": channel}, SlackCallOptions{Form: true})
	if err != nil {
		return nil, err
	}
	info, ok := r["channel"].(map[string]any)
	if !ok {
		return nil, errors.New("Slack conversations.info response has no channel")
	}
	s.slackRemember(channel, info)
	return info, nil
}

// UserEmail returns nil when the profile has no email or the API lookup fails
// with a SlackError. Negative lookups are cached for five minutes too.
func (s *SlackClient) UserEmail(ctx context.Context, user string) (*string, error) {
	key := "u:" + user
	profile, ok := s.slackCached(key)
	if !ok {
		r, err := s.Call(ctx, "users.info", map[string]any{"user": user}, SlackCallOptions{Form: true})
		if err == nil {
			u, ok := r["user"].(map[string]any)
			if !ok {
				return nil, errors.New("Slack users.info response has no user")
			}
			profile, _ = u["profile"].(map[string]any)
		} else if _, ok := err.(*SlackError); !ok {
			return nil, err
		}
		s.slackRemember(key, profile)
	}
	if email, ok := profile["email"].(string); ok {
		return &email, nil
	}
	return nil, nil
}

func slackCursor(r map[string]any) *string {
	meta, _ := r["response_metadata"].(map[string]any)
	if next, ok := meta["next_cursor"].(string); ok && next != "" {
		return &next
	}
	return nil
}

func slackList[T any](r map[string]any, key string) []T {
	if items, ok := r[key].([]T); ok {
		return items
	}
	items, _ := r[key].([]any)
	out := make([]T, 0, len(items))
	for _, item := range items {
		if v, ok := item.(T); ok {
			out = append(out, v)
		}
	}
	return out
}

// IsMember stops on an empty or repeated cursor. A context deadline limits
// each page to at most two seconds and disables rate-limit retries.
func (s *SlackClient) IsMember(ctx context.Context, channel, user string) (bool, error) {
	var cursor *string
	for {
		options := SlackCallOptions{Form: true}
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return false, errors.New("Slack membership lookup deadline")
			}
			zero := 0
			options.Timeout, options.Retries = min(2*time.Second, remaining), &zero
		}
		r, err := s.Call(ctx, "conversations.members", map[string]any{"channel": channel, "limit": 200, "cursor": cursor}, options)
		if err != nil {
			return false, err
		}
		if slices.Contains(slackList[string](r, "members"), user) {
			return true, nil
		}
		next := slackCursor(r)
		if next == nil || (cursor != nil && *next == *cursor) {
			return false, nil
		}
		cursor = next
	}
}

func (s *SlackClient) Members(ctx context.Context, channel string) ([]string, error) {
	out := []string{}
	var cursor *string
	for {
		r, err := s.Call(ctx, "conversations.members", map[string]any{"channel": channel, "limit": 500, "cursor": cursor}, SlackCallOptions{Form: true})
		if err != nil {
			return nil, err
		}
		out = append(out, slackList[string](r, "members")...)
		if cursor = slackCursor(r); cursor == nil {
			return out, nil
		}
	}
}

func (s *SlackClient) WorkspaceHumans(ctx context.Context) ([]string, error) {
	out := []string{}
	var cursor *string
	for {
		r, err := s.Call(ctx, "users.list", map[string]any{"limit": 200, "cursor": cursor}, SlackCallOptions{Form: true})
		if err != nil {
			return nil, err
		}
		for _, u := range slackList[map[string]any](r, "members") {
			if truthy(u["deleted"]) || truthy(u["is_bot"]) {
				continue
			}
			id, ok := u["id"].(string)
			if !ok {
				return nil, errors.New("Slack users.list member has no id")
			}
			if id != "USLACKBOT" {
				out = append(out, id)
			}
		}
		if cursor = slackCursor(r); cursor == nil {
			return out, nil
		}
	}
}

// HistorySince and Replies intentionally return one page. A zero limit uses
// the default of 100; callers needing reply cursors use RepliesPage.
func (s *SlackClient) HistorySince(ctx context.Context, channel, oldest string, limit int) ([]map[string]any, error) {
	if limit == 0 {
		limit = 100
	}
	r, err := s.Call(ctx, "conversations.history", map[string]any{"channel": channel, "oldest": oldest, "limit": limit}, SlackCallOptions{Form: true})
	return slackList[map[string]any](r, "messages"), err
}

func (s *SlackClient) Replies(ctx context.Context, channel, ts string, limit int) ([]map[string]any, error) {
	r, err := s.RepliesPage(ctx, channel, ts, limit, nil, SlackCallOptions{})
	return slackList[map[string]any](r, "messages"), err
}

func (s *SlackClient) RepliesPage(ctx context.Context, channel, ts string, limit int, cursor *string, options SlackCallOptions) (map[string]any, error) {
	if limit == 0 {
		limit = 100
	}
	options.Form = true
	return s.Call(ctx, "conversations.replies", map[string]any{"channel": channel, "ts": ts, "limit": limit, "cursor": cursor}, options)
}

func (s *SlackClient) CanvasContent(ctx context.Context, canvasID string) (string, error) {
	r, err := s.Call(ctx, "canvases.getContent", map[string]any{"canvas_id": canvasID, "content_type": "markdown"}, SlackCallOptions{})
	content, _ := r["content"].(string)
	return content, err
}

func (s *SlackClient) FileInfo(ctx context.Context, fileID string) (map[string]any, error) {
	r, err := s.Call(ctx, "files.info", map[string]any{"file": fileID}, SlackCallOptions{Form: true})
	if err != nil {
		return nil, err
	}
	if file, ok := r["file"].(map[string]any); ok {
		return file, nil
	}
	return map[string]any{}, nil
}

func (s *SlackClient) FileMeta(ctx context.Context, fileID string) (map[string]any, error) {
	return s.FileInfo(ctx, fileID)
}

func slackDownloadHost(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	return host == "slack.com" || host == "slack-files.com" || strings.HasSuffix(host, ".slack.com") || strings.HasSuffix(host, ".slack-files.com")
}

// Download sends the token only to HTTPS Slack CDN hosts and validates every
// redirect before making a new request (one initial request, up to three hops).
func (s *SlackClient) Download(ctx context.Context, rawURL string, maxBytes int) ([]byte, error) {
	const method = "download"
	if s.Token == "" {
		return nil, &SlackError{method, "no_token"}
	}
	u, err := url.Parse(rawURL)
	if err != nil || !slackDownloadHost(u) {
		return nil, &SlackError{method, "blocked_host"}
	}
	transport := http.DefaultTransport
	if s.HTTP != nil && s.HTTP.Transport != nil {
		transport = s.HTTP.Transport
	}
	for range 4 {
		data, location, err := s.slackDownloadHop(ctx, transport, u.String(), maxBytes)
		if location == nil || err != nil {
			return data, err
		}
		u, err = u.Parse(*location)
		if err != nil || !slackDownloadHost(u) {
			return nil, &SlackError{method, "blocked_redirect"}
		}
	}
	return nil, &SlackError{method, "redirects"}
}

// UploadExternal POSTs raw bytes to the pre-signed upload URL returned by
// files.getUploadURLExternal. No token is sent to the upload URL.
func (s *SlackClient) UploadExternal(ctx context.Context, rawURL string, data []byte) error {
	const method = "upload"
	u, err := url.Parse(rawURL)
	if err != nil || !slackDownloadHost(u) {
		return &SlackError{method, "blocked_host"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid Slack upload URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", SlackAPIUserAgent)
	// Upload bytes only ever go to the validated Slack host; never follow redirects.
	client := s.slackHTTP(30*time.Second, func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse })
	resp, err := client.Do(req)
	if err != nil {
		return slackIOError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Slack upload: http_%d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return slackIOError(ctx, err)
	}
	return nil
}

func (s *SlackClient) slackDownloadHop(ctx context.Context, transport http.RoundTripper, endpoint string, maxBytes int) ([]byte, *string, error) {
	const method = "download"
	hop, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := s.slackRequest(hop, http.MethodGet, endpoint, SlackDownloadUserAgent, nil)
	if err != nil {
		return nil, nil, err
	}
	// RoundTrip never follows or parses a redirect; we validate it ourselves.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, nil, slackIOError(hop, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
		location := resp.Header.Get("Location")
		return nil, &location, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &SlackError{method, fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		return nil, nil, &SlackError{method, "html_response"}
	}
	var out bytes.Buffer
	var chunk [65536]byte
	for {
		n, err := resp.Body.Read(chunk[:])
		if n > 0 {
			if n > maxBytes-out.Len() {
				return nil, nil, &SlackError{method, "too_large"}
			}
			out.Write(chunk[:n])
		}
		if err == io.EOF {
			return out.Bytes(), nil, nil
		}
		if err != nil {
			return nil, nil, slackIOError(hop, err)
		}
	}
}
