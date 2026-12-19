// google-token mints Google access tokens for the bot user, never for a caller-chosen subject.
package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	subject = "smkt.concierge@hlab.college"
	scopes  = "https://www.googleapis.com/auth/drive https://www.googleapis.com/auth/documents " +
		"https://www.googleapis.com/auth/spreadsheets https://www.googleapis.com/auth/calendar"
	grantType = "urn:ietf:params:oauth:grant-type:jwt-bearer"
)

type serviceAccount struct {
	Email    string `json:"client_email"`
	KeyID    string `json:"private_key_id"`
	Key      string `json:"private_key"`
	TokenURI string `json:"token_uri"`
}

type tokenService struct {
	keyPath string
	client  *http.Client
	now     func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (s *tokenService) mint() (string, time.Time, error) {
	var zero time.Time
	data, err := os.ReadFile(s.keyPath)
	if err != nil {
		return "", zero, errors.New("could not read service account key")
	}
	var sa serviceAccount
	if json.Unmarshal(data, &sa) != nil || sa.Email == "" || sa.KeyID == "" || sa.TokenURI == "" {
		return "", zero, errors.New("invalid service account JSON")
	}
	key, err := rsaKey(sa.Key)
	if err != nil {
		return "", zero, err
	}

	now := s.now().Unix()
	header := jwtPart(map[string]string{"alg": "RS256", "typ": "JWT", "kid": sa.KeyID})
	claims := jwtPart(map[string]any{
		"iss": sa.Email, "sub": subject, "scope": scopes, "aud": sa.TokenURI,
		"iat": now, "exp": now + 3600,
	})
	input := header + "." + claims
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", zero, errors.New("could not sign service account JWT")
	}
	resp, err := s.client.PostForm(sa.TokenURI, url.Values{
		"grant_type": {grantType}, "assertion": {input + "." + base64.RawURLEncoding.EncodeToString(sig)},
	})
	if err != nil {
		return "", zero, errors.New("token endpoint request failed")
	}
	defer resp.Body.Close()
	// Endpoint responses can contain credentials; don't include them in errors.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", zero, fmt.Errorf("token error %d", resp.StatusCode)
	}
	body := struct {
		Token     string      `json:"access_token"`
		ExpiresIn json.Number `json:"expires_in"`
	}{ExpiresIn: "3600"} // json.Number accepts both numeric and quoted lifetimes.
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body) != nil || body.Token == "" {
		return "", zero, errors.New("invalid token response")
	}
	lifetime, err := body.ExpiresIn.Int64()
	if err != nil || lifetime <= 0 || lifetime > math.MaxInt64-now {
		return "", zero, errors.New("invalid token lifetime")
	}
	return body.Token, time.Unix(now+lifetime, 0), nil
}

func rsaKey(raw string) (*rsa.PrivateKey, error) {
	invalid := errors.New("invalid RSA private key")
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return nil, invalid
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if rsaKey, ok := key.(*rsa.PrivateKey); err == nil && ok {
			return rsaKey, nil
		}
	case "RSA PRIVATE KEY":
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return key, nil
		}
	}
	return nil, invalid
}

func jwtPart(fields any) string {
	b, _ := json.Marshal(fields) // JWT fields here are always strings and integers.
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *tokenService) cachedToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == "" || s.now().After(s.expires.Add(-10*time.Minute)) {
		token, expires, err := s.mint()
		if err != nil {
			return "", err
		}
		s.token, s.expires = token, expires
	}
	return s.token, nil
}

func (s *tokenService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	switch r.URL.RequestURI() {
	case "/healthz":
		w.WriteHeader(http.StatusOK)
	case "/token":
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		token, err := s.cachedToken()
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "google token unavailable: %s", err)
			return
		}
		io.WriteString(w, token)
	default:
		http.NotFound(w, r)
	}
}

func run(args []string) error {
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	keyPath := os.Getenv("PARATARO_GOOGLE_KEY")
	if keyPath == "" {
		keyPath = "/run/secrets/google-sa.json"
	}
	s := &tokenService{keyPath: keyPath, client: client, now: time.Now}
	if len(args) == 0 {
		token, _, err := s.mint()
		if err != nil {
			return err
		}
		_, err = fmt.Println(token)
		return err
	}

	port := "8080"
	if len(args) == 2 {
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 1 || n > 65535 {
			return errors.New("port must be between 1 and 65535")
		}
		port = strconv.Itoa(n)
	} else if len(args) != 1 {
		return errors.New("usage: google-token [serve [PORT] | health [PORT]]")
	}
	switch args[0] {
	case "serve":
		srv := http.Server{Addr: ":" + port, Handler: s, ReadHeaderTimeout: 5 * time.Second}
		return srv.ListenAndServe()
	case "health":
		client.Timeout = 3 * time.Second
		resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil {
			return errors.New("google-token health probe failed")
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("google-token health probe: HTTP %d", resp.StatusCode)
		}
		return nil
	default:
		return errors.New("usage: google-token [serve [PORT] | health [PORT]]")
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
