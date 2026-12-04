package keeper

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GitHub talks to the REST API as the fork-keeper GitHub App, installed on the
// organization that holds the forks.
type GitHub struct {
	AppID string
	Key   *rsa.PrivateKey
	Org   string
	API   string // https://api.github.com
	HTTP  *http.Client

	mu        sync.Mutex
	install   int64
	token     string
	expiresAt time.Time
}

// ParseKey reads the App's PEM private key (PKCS#1 as GitHub issues it, or PKCS#8).
func ParseKey(b []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("private key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rk, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// jwt signs the short-lived token that identifies the App itself.
func (g *GitHub) jwt(now time.Time) (string, error) {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	c, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": g.AppID})
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return in + "." + b64(sig), nil
}

// Error is a non-2xx answer from GitHub.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return fmt.Sprintf("github: %d %s", e.Status, e.Body) }

// IsNotFound reports a 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (g *GitHub) raw(ctx context.Context, auth, method, path string, body any, accept string) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	url := path
	if !strings.HasPrefix(path, "https://") {
		url = g.API + path
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 != 2 {
		return nil, &Error{res.StatusCode, strings.TrimSpace(string(b))}
	}
	return b, nil
}

// Token returns the installation token for the whole organization, renewed
// ten minutes before it expires.
func (g *GitHub) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Until(g.expiresAt) > 10*time.Minute {
		return g.token, nil
	}
	tok, exp, err := g.newToken(ctx, nil)
	if err != nil {
		return "", err
	}
	g.token, g.expiresAt = tok, exp
	return tok, nil
}

func (g *GitHub) installation(ctx context.Context) (int64, error) {
	if g.install != 0 {
		return g.install, nil
	}
	j, err := g.jwt(time.Now())
	if err != nil {
		return 0, err
	}
	b, err := g.raw(ctx, "Bearer "+j, "GET", "/orgs/"+g.Org+"/installation", nil, "")
	if err != nil {
		return 0, fmt.Errorf("the GitHub App is not installed on %s: %w", g.Org, err)
	}
	var in struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return 0, err
	}
	g.install = in.ID
	return in.ID, nil
}

func (g *GitHub) newToken(ctx context.Context, scope any) (string, time.Time, error) {
	id, err := g.installation(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	j, err := g.jwt(time.Now())
	if err != nil {
		return "", time.Time{}, err
	}
	b, err := g.raw(ctx, "Bearer "+j, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", id), scope, "")
	if err != nil {
		return "", time.Time{}, err
	}
	var t struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(b, &t); err != nil {
		return "", time.Time{}, err
	}
	return t.Token, t.ExpiresAt, nil
}

// RepoToken is a token for one repository that can push branches and open
// pull requests and comments, and nothing else. It is what the fix bot gets.
func (g *GitHub) RepoToken(ctx context.Context, repo string) (string, error) {
	tok, _, err := g.newToken(ctx, map[string]any{
		"repositories": []string{repo},
		"permissions":  map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "actions": "read", "metadata": "read"},
	})
	return tok, err
}

// Do calls the API as the App's installation and decodes JSON into out (if not nil).
func (g *GitHub) Do(ctx context.Context, method, path string, body, out any) error {
	b, err := g.Raw(ctx, method, path, body, "")
	if err != nil || out == nil || len(b) == 0 {
		return err
	}
	return json.Unmarshal(b, out)
}

// Raw calls the API and returns the body as is; accept chooses the media type.
func (g *GitHub) Raw(ctx context.Context, method, path string, body any, accept string) ([]byte, error) {
	tok, err := g.Token(ctx)
	if err != nil {
		return nil, err
	}
	return g.raw(ctx, "token "+tok, method, path, body, accept)
}
