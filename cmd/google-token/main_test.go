package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeServiceAccount(t *testing.T, key *rsa.PrivateKey, endpoint string) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(serviceAccount{
		Email: "issuer@example.test", KeyID: "test-key-id", TokenURI: endpoint,
		Key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "google-sa.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTokenExchangeAndCache(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1800000000, 0)
	now := start
	var calls atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if fail.Load() {
			http.Error(w, "DO NOT ECHO: fake private key and fake access token", http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" || r.ParseForm() != nil ||
			r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			t.Error("invalid token request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parts := strings.Split(r.PostForm.Get("assertion"), ".")
		if len(parts) != 3 {
			t.Error("invalid assertion format")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		decoded := make([][]byte, 3)
		for i, part := range parts {
			b, err := base64.RawURLEncoding.DecodeString(part)
			if err != nil {
				t.Error("invalid assertion encoding")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			decoded[i] = b
		}
		var header, claims map[string]any
		if json.Unmarshal(decoded[0], &header) != nil || json.Unmarshal(decoded[1], &claims) != nil {
			t.Error("invalid assertion JSON")
		}
		if want := (map[string]any{"alg": "RS256", "typ": "JWT", "kid": "test-key-id"}); !reflect.DeepEqual(header, want) {
			t.Errorf("wrong header: %v", header)
		}
		issued := start.Unix() + map[int32]int64{1: 0, 2: 601, 4: 1261}[call]
		want := map[string]any{
			"iss": "issuer@example.test", "sub": "smkt.concierge@hlab.college", "aud": "http://" + r.Host + "/oauth/token",
			"scope": "https://www.googleapis.com/auth/drive https://www.googleapis.com/auth/documents " +
				"https://www.googleapis.com/auth/spreadsheets https://www.googleapis.com/auth/calendar",
			"iat": float64(issued), "exp": float64(issued + 3600),
		}
		if !reflect.DeepEqual(claims, want) {
			t.Errorf("wrong claims: %v", claims)
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], decoded[2]); err != nil {
			t.Errorf("signature verification failed: %v", err)
		}
		fmt.Fprintf(w, `{"access_token":"fake-%d","expires_in":"1200"}`, call)
	}))
	defer server.Close()
	s := &tokenService{keyPath: writeServiceAccount(t, key, server.URL+"/oauth/token"), client: server.Client(), now: func() time.Time { return now }}
	check := func(wantCode int, wantBody string, wantCalls int32) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/token", nil))
		if w.Code != wantCode || w.Body.String() != wantBody || calls.Load() != wantCalls || w.Header().Get("Content-Type") != "text/plain" {
			t.Fatalf("got code=%d body=%q calls=%d headers=%v", w.Code, w.Body, calls.Load(), w.Header())
		}
	}
	check(200, "fake-1", 1)
	now = now.Add(10 * time.Minute)
	check(200, "fake-1", 1)
	now = now.Add(time.Second)
	check(200, "fake-2", 2)
	now = now.Add(11 * time.Minute)
	fail.Store(true)
	check(503, "google token unavailable: token error 400", 3)
	fail.Store(false)
	check(200, "fake-4", 4)
}

func TestRoutesWithMissingKey(t *testing.T) {
	s := &tokenService{keyPath: filepath.Join(t.TempDir(), "missing"), now: time.Now}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/healthz", 200},
		{"GET", "/token", 503},
		{"GET", "/token?subject=other", 404},
		{"GET", "/tok%65n", 404},
		{"GET", "/", 404},
		{"HEAD", "/token", 404},
		{"POST", "/token", 404},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code {
			t.Errorf("%s %s: got HTTP %d, want %d", tc.method, tc.path, w.Code, tc.code)
		}
		if tc.code == 503 && !strings.HasPrefix(w.Body.String(), "google token unavailable: ") {
			t.Errorf("unexpected error body: %q", w.Body)
		}
	}
}
