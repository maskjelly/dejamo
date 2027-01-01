package trust

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

// DefaultGitHubIssuer is the issuer of github.com's Actions ID tokens.
const DefaultGitHubIssuer = "https://token.actions.githubusercontent.com"

// JWKSProvider returns the RSA public key with the given key id that issuer
// signs with.
type JWKSProvider interface {
	Key(issuer, kid string) (*rsa.PublicKey, error)
}

// githubClaims are the claims of an Actions ID token that dejamo relies on.
type githubClaims struct {
	Issuer            string          `json:"iss"`
	Audience          json.RawMessage `json:"aud"`
	IssuedAt          int64           `json:"iat"`
	Repository        string          `json:"repository"`
	Ref               string          `json:"ref"`
	SHA               string          `json:"sha"`
	EventName         string          `json:"event_name"`
	WorkflowRef       string          `json:"workflow_ref"`
	JobWorkflowRef    string          `json:"job_workflow_ref"`
	RunID             string          `json:"run_id"`
	RunAttempt        string          `json:"run_attempt"`
	Actor             string          `json:"actor"`
	RunnerEnvironment string          `json:"runner_environment"`
}

func (c *githubClaims) describe() string {
	s := "GitHub Actions run " + c.RunID
	if c.EventName != "" {
		s += " (" + c.EventName + ")"
	}
	return s
}

func (c *githubClaims) audiences() []string {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return []string{one}
	}
	var many []string
	if json.Unmarshal(c.Audience, &many) == nil {
		return many
	}
	return nil
}

// verifyGitHubToken checks that jwt is a GitHub Actions ID token that was
// minted for exactly this record by a job the rule trusts.
//
// The token is used as a signature: GitHub signs the claims, and the audience
// claim carries the record's body digest, so the token binds the record to
// the workflow that requested it. Its short expiry is deliberately ignored;
// what matters is that it was valid when issued and is not older than the
// rule allows.
func verifyGitHubToken(jwt, wantAud string, rule *GitHubRule, jwks JWKSProvider, now time.Time) (*githubClaims, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("malformed token header")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return nil, errors.New("malformed token header")
	}
	if header.Alg != "RS256" {
		return nil, fmt.Errorf("token algorithm %q is not RS256", header.Alg)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed token payload")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed token signature")
	}
	var claims githubClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, errors.New("malformed token claims")
	}
	issuer := rule.Issuer
	if issuer == "" {
		issuer = DefaultGitHubIssuer
	}
	if claims.Issuer != issuer {
		return nil, fmt.Errorf("token issuer %q is not %q", claims.Issuer, issuer)
	}
	if jwks == nil {
		return nil, errors.New("no source of issuer keys")
	}
	pub, err := jwks.Key(issuer, header.Kid)
	if err != nil {
		return nil, fmt.Errorf("issuer key %q: %w", header.Kid, err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("token signature does not verify")
	}
	audOK := false
	for _, a := range claims.audiences() {
		if a == wantAud {
			audOK = true
		}
	}
	if !audOK {
		return nil, errors.New("token was not issued for this record")
	}
	if rule.Repository == "" || claims.Repository != rule.Repository {
		return nil, fmt.Errorf("token repository %q is not %q", claims.Repository, rule.Repository)
	}
	wfOK := false
	for _, w := range rule.Workflows {
		if w == claims.JobWorkflowRef {
			wfOK = true
		}
	}
	if !wfOK {
		return nil, fmt.Errorf("workflow %q is not trusted", claims.JobWorkflowRef)
	}
	runners := rule.Runners
	if len(runners) == 0 {
		// A self-hosted machine may keep state between jobs and may be
		// reachable by people who cannot change the workflow, so it has to
		// be named on purpose.
		runners = []string{"github-hosted"}
	}
	runnerOK := false
	for _, r := range runners {
		if r == claims.RunnerEnvironment {
			runnerOK = true
		}
	}
	if !runnerOK {
		return nil, fmt.Errorf("runner environment %q is not trusted", claims.RunnerEnvironment)
	}
	maxAge := rule.MaxAgeDays
	if maxAge <= 0 {
		maxAge = 30
	}
	issued := time.Unix(claims.IssuedAt, 0)
	if issued.After(now.Add(5 * time.Minute)) {
		return nil, errors.New("token is from the future")
	}
	if now.Sub(issued) > time.Duration(maxAge)*24*time.Hour {
		return nil, fmt.Errorf("token is older than %d days", maxAge)
	}
	return &claims, nil
}

// GitHubSigner signs records inside a GitHub Actions job that has the
// id-token: write permission.
type GitHubSigner struct {
	RequestURL   string // ACTIONS_ID_TOKEN_REQUEST_URL
	RequestToken string // ACTIONS_ID_TOKEN_REQUEST_TOKEN
	Client       *http.Client
}

// GitHubSignerFromEnv returns a signer when the job can request ID tokens.
func GitHubSignerFromEnv() *GitHubSigner {
	u, t := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if u == "" || t == "" {
		return nil
	}
	return &GitHubSigner{RequestURL: u, RequestToken: t}
}

// Describe names the signer.
func (g *GitHubSigner) Describe() string { return "GitHub Actions ID token" }

// Sign requests an ID token whose audience is the body digest.
func (g *GitHubSigner) Sign(bodyDigest string) (*record.Sig, error) {
	u, err := url.Parse(g.RequestURL)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("audience", Audience(bodyDigest))
	u.RawQuery = q.Encode()
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "bearer "+g.RequestToken)
	req.Header.Set("Accept", "application/json")
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("requesting ID token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("requesting ID token: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Value == "" {
		return nil, errors.New("requesting ID token: unexpected response")
	}
	return &record.Sig{Alg: "github-oidc", JWT: out.Value}, nil
}

// jwksFetchTimeout bounds one fetch of an issuer's keys: connecting, TLS,
// response headers and body together.
const jwksFetchTimeout = 10 * time.Second

// HTTPJWKS fetches issuer keys over HTTPS and caches them in memory and, when
// CacheDir is set, on disk.
//
// Within one HTTPJWKS, concurrent lookups for the same issuer share one
// fetch, and an issuer whose fetch failed is not asked again: every later
// lookup for it fails at once with the first failure. A hanging issuer
// therefore costs at most one fetch timeout per process, not one per record.
// After a successful fetch the issuer is not asked again either: a key id it
// did not publish stays unknown for the rest of the process. Redirects are
// never followed.
type HTTPJWKS struct {
	CacheDir string
	Client   *http.Client

	timeout time.Duration // zero means jwksFetchTimeout; set by tests

	mu       sync.Mutex
	keys     map[string]map[string]*rsa.PublicKey // issuer -> kid -> key
	failed   map[string]error                     // issuer -> first fetch failure
	inflight map[string]*jwksCall                 // issuer -> lookup in progress
	fetched  map[string]bool                      // issuer -> asked successfully
}

// jwksCall is one lookup of an issuer's keys that other callers can wait on.
type jwksCall struct {
	done    chan struct{}
	err     error
	network bool // the lookup asked the issuer, not only the disk cache
}

type jwkSet struct {
	Keys []struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

// Key implements JWKSProvider.
func (h *HTTPJWKS) Key(issuer, kid string) (*rsa.PublicKey, error) {
	for {
		h.mu.Lock()
		if h.keys == nil {
			h.keys = make(map[string]map[string]*rsa.PublicKey)
			h.failed = make(map[string]error)
			h.inflight = make(map[string]*jwksCall)
			h.fetched = make(map[string]bool)
		}
		if k, ok := h.keys[issuer][kid]; ok {
			h.mu.Unlock()
			return k, nil
		}
		if err := h.failed[issuer]; err != nil {
			h.mu.Unlock()
			return nil, err
		}
		if h.fetched[issuer] {
			// Each issuer is asked at most once per process: a key id
			// missing from what it published is not asked about again.
			h.mu.Unlock()
			return nil, errors.New("not published by the issuer")
		}
		c := h.inflight[issuer]
		if c == nil {
			c = &jwksCall{done: make(chan struct{})}
			h.inflight[issuer] = c
			h.mu.Unlock()
			h.run(c, issuer, kid)
		} else {
			h.mu.Unlock()
			<-c.done
		}
		if c.err != nil {
			return nil, c.err
		}
		h.mu.Lock()
		k, ok := h.keys[issuer][kid]
		h.mu.Unlock()
		if ok {
			return k, nil
		}
		if c.network {
			return nil, errors.New("not published by the issuer")
		}
		// The lookup this caller waited on was answered from the disk
		// cache for another key id; look again, this time at the issuer.
	}
}

// run performs c for issuer and publishes its outcome.
func (h *HTTPJWKS) run(c *jwksCall, issuer, kid string) {
	defer func() {
		h.mu.Lock()
		delete(h.inflight, issuer)
		if c.err != nil {
			h.failed[issuer] = c.err
		} else if c.network {
			h.fetched[issuer] = true
		}
		h.mu.Unlock()
		close(c.done)
	}()
	c.err = errors.New("lookup did not finish") // replaced unless run panics
	c.network, c.err = h.lookup(issuer, kid)
	if c.err != nil {
		c.err = fmt.Errorf("keys of issuer %s could not be fetched: %w", issuer, c.err)
	}
}

// lookup loads issuer's keys from the disk cache and, unless that already
// has kid, from the issuer. It reports whether it asked the issuer.
func (h *HTTPJWKS) lookup(issuer, kid string) (bool, error) {
	cache := ""
	if h.CacheDir != "" {
		cache = jwksCachePath(h.CacheDir, issuer)
		// A cache file someone else could have written is treated as
		// absent: it would decide which keys vouch for records.
		if b, err := readPrivateFile(cache, 0o022); err == nil {
			if set, err := ParseJWKS(b); err == nil {
				h.mu.Lock()
				h.merge(issuer, set)
				_, ok := h.keys[issuer][kid]
				h.mu.Unlock()
				if ok {
					return false, nil
				}
			}
		}
	}
	set, err := h.fetch(issuer)
	if err != nil {
		return true, err
	}
	h.mu.Lock()
	h.merge(issuer, set)
	var dump []byte
	if cache != "" {
		dump = h.dump(issuer)
	}
	h.mu.Unlock()
	if cache != "" {
		// Keep keys seen earlier: the issuer rotates keys, and records
		// signed with a retired key stay verifiable for as long as the
		// policy's age limit allows. A failed write only costs a fetch
		// next time.
		writeCache(h.CacheDir, cache, dump)
	}
	return true, nil
}

// fetch downloads issuer's key set within one deadline.
func (h *HTTPJWKS) fetch(issuer string) (map[string]*rsa.PublicKey, error) {
	timeout := h.timeout
	if timeout <= 0 {
		timeout = jwksFetchTimeout
	}
	// The context bounds every phase, including reading the body; a
	// client's own Timeout, if shorter, still applies.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(issuer, "/")+"/.well-known/jwks", nil)
	if err != nil {
		return nil, err
	}
	// Keys come only from the issuer named in the policy: a redirect is
	// not followed, and its answer fails the fetch below.
	var client http.Client
	if h.Client != nil {
		client = *h.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	set, err := ParseJWKS(b)
	if err != nil {
		return nil, fmt.Errorf("malformed key set: %w", err)
	}
	return set, nil
}

func jwksCachePath(dir, issuer string) string {
	sum := sha256.Sum256([]byte(issuer))
	return filepath.Join(dir, fmt.Sprintf("jwks-%x.json", sum[:6]))
}

// writeCache replaces path with data, readable by the owner only. The file
// is written beside path and renamed into place, so readers never see half a
// file and a symbolic link at path is replaced rather than followed.
func writeCache(dir, path string, data []byte) {
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Chmod(tmp, 0o600) != nil || os.Rename(tmp, path) != nil {
		os.Remove(tmp)
	}
}

// merge adds set to issuer's keys. h.mu must be held.
func (h *HTTPJWKS) merge(issuer string, set map[string]*rsa.PublicKey) {
	if h.keys[issuer] == nil {
		h.keys[issuer] = make(map[string]*rsa.PublicKey)
	}
	for kid, k := range set {
		h.keys[issuer][kid] = k
	}
}

// dump renders issuer's keys as a key set. h.mu must be held.
func (h *HTTPJWKS) dump(issuer string) []byte {
	var set jwkSet
	for kid, k := range h.keys[issuer] {
		set.Keys = append(set.Keys, struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		}{
			Kty: "RSA",
			Kid: kid,
			N:   base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
			E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
		})
	}
	b, _ := json.Marshal(set)
	return b
}

// ParseJWKS parses a JSON Web Key Set into RSA public keys by key id.
func ParseJWKS(data []byte) (map[string]*rsa.PublicKey, error) {
	var set jwkSet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, err
	}
	out := make(map[string]*rsa.PublicKey)
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(n) == 0 || len(e) == 0 {
			continue
		}
		exp := new(big.Int).SetBytes(e)
		if !exp.IsInt64() || exp.Int64() > 1<<31-1 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exp.Int64())}
	}
	return out, nil
}

// StaticJWKS serves keys from memory. It is used in tests and for pinning.
type StaticJWKS map[string]*rsa.PublicKey

// Key implements JWKSProvider.
func (s StaticJWKS) Key(_ string, kid string) (*rsa.PublicKey, error) {
	if k, ok := s[kid]; ok {
		return k, nil
	}
	return nil, errors.New("unknown key id")
}
