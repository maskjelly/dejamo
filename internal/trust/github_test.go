package trust

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

var (
	rsaOnce sync.Once
	rsaKeys [2]*rsa.PrivateKey
)

// testRSA returns two 2048-bit keys, generated once per test binary.
func testRSA(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	rsaOnce.Do(func() {
		for i := range rsaKeys {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			rsaKeys[i] = k
		}
	})
	return rsaKeys[0], rsaKeys[1]
}

const (
	testRepo = "owner/name"
	testWF   = "owner/name/.github/workflows/dejamo.yml@refs/heads/main"
	testKid  = "kid1"
)

var testNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jsonB64(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b64(b)
}

func rsSign(t *testing.T, key *rsa.PrivateKey, signingInput string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return b64(sig)
}

// mint builds an RS256 JWT.
func mint(t *testing.T, key *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	in := jsonB64(t, header) + "." + jsonB64(t, claims)
	return in + "." + rsSign(t, key, in)
}

func goodHeader() map[string]any { return map[string]any{"alg": "RS256", "typ": "JWT", "kid": testKid} }

func goodClaims(r *record.Record) map[string]any {
	iat := testNow.Add(-time.Hour)
	return map[string]any{
		"iss":                DefaultGitHubIssuer,
		"aud":                Audience(r.BodyDigest()),
		"iat":                iat.Unix(),
		"nbf":                iat.Unix(),
		"exp":                iat.Add(10 * time.Minute).Unix(),
		"repository":         testRepo,
		"ref":                "refs/heads/main",
		"sha":                "abc",
		"event_name":         "push",
		"workflow_ref":       testWF,
		"job_workflow_ref":   testWF,
		"run_id":             "4242",
		"run_attempt":        "1",
		"actor":              "octo",
		"runner_environment": "github-hosted",
	}
}

func ghVerifier(t *testing.T, rule *GitHubRule) *Verifier {
	k, _ := testRSA(t)
	if rule == nil {
		rule = &GitHubRule{Repository: testRepo, Workflows: []string{testWF}}
	}
	return &Verifier{
		Policy: &Policy{GitHub: rule},
		JWKS:   StaticJWKS{testKid: &k.PublicKey},
		Now:    func() time.Time { return testNow },
	}
}

func withJWT(r *record.Record, jwt string) *record.Record {
	r.Sig = &record.Sig{Alg: "github-oidc", JWT: jwt}
	return r
}

func TestGitHubVerifySuccess(t *testing.T) {
	k, _ := testRSA(t)
	r := testRecord("ns")
	withJWT(r, mint(t, k, goodHeader(), goodClaims(r)))
	got, err := ghVerifier(t, nil).Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != TierCI || !strings.Contains(got.Signer, "4242") {
		t.Fatalf("got %+v", got)
	}
	// Survives encoding.
	dec, err := record.Decode(r.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ghVerifier(t, nil).Verify(dec); err != nil {
		t.Fatal(err)
	}

	// Custom tier; no isolation requirement for it by default.
	r2 := testRecord("view")
	withJWT(r2, mint(t, k, goodHeader(), goodClaims(r2)))
	got, err = ghVerifier(t, &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, Tier: "gh"}).Verify(r2)
	if err != nil || got.Tier != "gh" {
		t.Fatalf("custom tier: %+v %v", got, err)
	}
	// Default ci tier rejects a view-isolated record even with a valid token.
	if _, err := ghVerifier(t, nil).Verify(r2); err == nil {
		t.Fatal("ci tier accepted a view-isolated record")
	}

	// Explicit issuer (GHES).
	r3 := testRecord("ns")
	c := goodClaims(r3)
	c["iss"] = "https://ghes.example.com/_services/token"
	withJWT(r3, mint(t, k, goodHeader(), c))
	if _, err := ghVerifier(t, &GitHubRule{Issuer: "https://ghes.example.com/_services/token", Repository: testRepo, Workflows: []string{testWF}}).Verify(r3); err != nil {
		t.Fatalf("custom issuer: %v", err)
	}
	if _, err := ghVerifier(t, nil).Verify(r3); err == nil {
		t.Fatal("GHES token accepted under the github.com rule")
	}
}

func TestGitHubVerifyRejects(t *testing.T) {
	k, other := testRSA(t)
	type tc struct {
		name string
		rule *GitHubRule
		// build returns the JWT for r.
		build func(t *testing.T, r *record.Record) string
		ok    bool
	}
	claimsWith := func(mut func(c map[string]any)) func(t *testing.T, r *record.Record) string {
		return func(t *testing.T, r *record.Record) string {
			c := goodClaims(r)
			mut(c)
			return mint(t, k, goodHeader(), c)
		}
	}
	cases := []tc{
		{name: "wrong audience", build: func(t *testing.T, r *record.Record) string {
			o := testRecord("ns")
			o.Result.Exit = 1
			return mint(t, k, goodHeader(), goodClaims(o))
		}},
		{name: "raw digest as audience", build: claimsWith(func(c map[string]any) {
			c["aud"] = strings.TrimPrefix(c["aud"].(string), "dejamo:v1:")
		})},
		{name: "aud array without match", build: claimsWith(func(c map[string]any) {
			c["aud"] = []string{"sigstore", "dejamo:v1:" + strings.Repeat("0", 64)}
		})},
		{name: "aud array with match", ok: true, build: claimsWith(func(c map[string]any) {
			c["aud"] = []string{"sigstore", c["aud"].(string)}
		})},
		{name: "aud missing", build: claimsWith(func(c map[string]any) { delete(c, "aud") })},
		{name: "aud number", build: claimsWith(func(c map[string]any) { c["aud"] = 5 })},
		{name: "wrong repository", build: claimsWith(func(c map[string]any) { c["repository"] = "evil/name" })},
		{name: "repository prefix", build: claimsWith(func(c map[string]any) { c["repository"] = "owner/name-fork" })},
		{name: "repository missing", build: claimsWith(func(c map[string]any) { delete(c, "repository") })},
		{name: "rule without repository", rule: &GitHubRule{Workflows: []string{testWF}}, build: claimsWith(func(c map[string]any) { c["repository"] = "" })},
		{name: "workflow at pull ref", build: claimsWith(func(c map[string]any) {
			c["job_workflow_ref"] = "owner/name/.github/workflows/dejamo.yml@refs/pull/5/merge"
		})},
		{name: "workflow_ref trusted but job_workflow_ref not", build: claimsWith(func(c map[string]any) {
			c["job_workflow_ref"] = "owner/name/.github/workflows/other.yml@refs/heads/main"
		})},
		{name: "workflow missing", build: claimsWith(func(c map[string]any) { delete(c, "job_workflow_ref") })},
		{name: "rule without workflows", rule: &GitHubRule{Repository: testRepo}, build: claimsWith(func(c map[string]any) {})},
		{name: "wrong issuer", build: claimsWith(func(c map[string]any) { c["iss"] = "https://evil.example.com" })},
		{name: "issuer trailing slash", build: claimsWith(func(c map[string]any) { c["iss"] = DefaultGitHubIssuer + "/" })},
		{name: "alg none", build: func(t *testing.T, r *record.Record) string {
			h := goodHeader()
			h["alg"] = "none"
			return jsonB64(t, h) + "." + jsonB64(t, goodClaims(r)) + "."
		}},
		{name: "alg HS256 with public key as secret", build: func(t *testing.T, r *record.Record) string {
			h := goodHeader()
			h["alg"] = "HS256"
			in := jsonB64(t, h) + "." + jsonB64(t, goodClaims(r))
			var macs []string
			for _, secret := range [][]byte{x509.MarshalPKCS1PublicKey(&k.PublicKey), k.PublicKey.N.Bytes()} {
				m := hmac.New(sha256.New, secret)
				m.Write([]byte(in))
				macs = append(macs, b64(m.Sum(nil)))
			}
			return in + "." + macs[0]
		}},
		{name: "alg RS256 lowercase", build: func(t *testing.T, r *record.Record) string {
			h := goodHeader()
			h["alg"] = "rs256"
			return mint(t, k, h, goodClaims(r))
		}},
		{name: "payload altered after signing", build: func(t *testing.T, r *record.Record) string {
			tok := mint(t, k, goodHeader(), goodClaims(r))
			parts := strings.Split(tok, ".")
			c := goodClaims(r)
			c["job_workflow_ref"] = testWF // same
			c["run_id"] = "9999"
			parts[1] = jsonB64(t, c)
			return strings.Join(parts, ".")
		}},
		{name: "header altered after signing", build: func(t *testing.T, r *record.Record) string {
			tok := mint(t, k, goodHeader(), goodClaims(r))
			parts := strings.Split(tok, ".")
			h := goodHeader()
			h["typ"] = "jwt"
			parts[0] = jsonB64(t, h)
			return strings.Join(parts, ".")
		}},
		{name: "signed by another key", build: func(t *testing.T, r *record.Record) string {
			return mint(t, other, goodHeader(), goodClaims(r))
		}},
		{name: "unknown kid", build: func(t *testing.T, r *record.Record) string {
			h := goodHeader()
			h["kid"] = "kid2"
			return mint(t, k, h, goodClaims(r))
		}},
		{name: "iat older than MaxAgeDays", rule: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, MaxAgeDays: 7},
			build: claimsWith(func(c map[string]any) { c["iat"] = testNow.Add(-8 * 24 * time.Hour).Unix() })},
		{name: "iat within MaxAgeDays", ok: true, rule: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, MaxAgeDays: 7},
			build: claimsWith(func(c map[string]any) { c["iat"] = testNow.Add(-6 * 24 * time.Hour).Unix() })},
		{name: "iat older than default 30 days", build: claimsWith(func(c map[string]any) { c["iat"] = testNow.Add(-31 * 24 * time.Hour).Unix() })},
		{name: "iat missing", build: claimsWith(func(c map[string]any) { delete(c, "iat") })},
		{name: "iat in the future", build: claimsWith(func(c map[string]any) { c["iat"] = testNow.Add(6 * time.Minute).Unix() })},
		{name: "iat slightly in the future", ok: true, build: claimsWith(func(c map[string]any) { c["iat"] = testNow.Add(4 * time.Minute).Unix() })},
		{name: "runner not allowed", rule: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, Runners: []string{"github-hosted"}},
			build: claimsWith(func(c map[string]any) { c["runner_environment"] = "self-hosted" })},
		{name: "runner allowed", ok: true, rule: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, Runners: []string{"github-hosted"}},
			build: claimsWith(func(c map[string]any) {})},
		{name: "runner missing when restricted", rule: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}, Runners: []string{"github-hosted"}},
			build: claimsWith(func(c map[string]any) { delete(c, "runner_environment") })},
		{name: "two segments", build: func(t *testing.T, r *record.Record) string {
			tok := mint(t, k, goodHeader(), goodClaims(r))
			return tok[:strings.LastIndexByte(tok, '.')]
		}},
		{name: "four segments", build: func(t *testing.T, r *record.Record) string {
			return mint(t, k, goodHeader(), goodClaims(r)) + ".x"
		}},
		{name: "empty token", build: func(t *testing.T, r *record.Record) string { return "" }},
		{name: "padded base64 signature", build: func(t *testing.T, r *record.Record) string {
			return mint(t, k, goodHeader(), goodClaims(r)) + "=="
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := testRecord("ns")
			withJWT(r, c.build(t, r))
			_, err := ghVerifier(t, c.rule).Verify(r)
			if c.ok && err != nil {
				t.Fatalf("rejected: %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestGitHubVerifyPolicyGaps(t *testing.T) {
	k, _ := testRSA(t)
	r := testRecord("ns")
	withJWT(r, mint(t, k, goodHeader(), goodClaims(r)))
	for name, v := range map[string]*Verifier{
		"nil policy":     {JWKS: StaticJWKS{testKid: &k.PublicKey}, Now: func() time.Time { return testNow }},
		"no GitHub rule": {Policy: &Policy{}, JWKS: StaticJWKS{testKid: &k.PublicKey}, Now: func() time.Time { return testNow }},
		"no JWKS":        {Policy: &Policy{GitHub: &GitHubRule{Repository: testRepo, Workflows: []string{testWF}}}, Now: func() time.Time { return testNow }},
	} {
		if _, err := v.Verify(r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The token's exp is deliberately ignored: only iat and MaxAgeDays count.
func TestGitHubExpiredTokenStillVerifies(t *testing.T) {
	k, _ := testRSA(t)
	r := testRecord("ns")
	c := goodClaims(r)
	iat := testNow.Add(-3 * 24 * time.Hour)
	c["iat"], c["nbf"], c["exp"] = iat.Unix(), iat.Unix(), iat.Add(10*time.Minute).Unix()
	withJWT(r, mint(t, k, goodHeader(), c))
	if _, err := ghVerifier(t, nil).Verify(r); err != nil {
		t.Fatal(err)
	}
}

// A token is bound to one record: moving it onto a tampered copy fails.
func TestGitHubTokenNotTransferable(t *testing.T) {
	k, _ := testRSA(t)
	r := testRecord("ns")
	withJWT(r, mint(t, k, goodHeader(), goodClaims(r)))
	for name, mut := range map[string]func(r *record.Record){
		"Result.Exit":        func(r *record.Record) { r.Result.Exit = 0; r.Result.DurationMs++ },
		"manifest file id":   func(r *record.Record) { r.Manifest.Files[0][2] = "x" },
		"L1":                 func(r *record.Record) { r.L1 = strings.Repeat("c", 64) },
		"Executor.Isolation": func(r *record.Record) { r.Executor.Isolation = "seatbelt" },
		"Origin.Stage":       func(r *record.Record) { r.Origin.Stage = "pr" },
	} {
		c, err := record.Decode(r.Encode())
		if err != nil {
			t.Fatal(err)
		}
		mut(c)
		if _, err := ghVerifier(t, nil).Verify(c); err == nil {
			t.Errorf("%s: tampered record accepted", name)
		}
	}
}

func TestGitHubSignerSign(t *testing.T) {
	digest := strings.Repeat("d", 64)
	var gotAuth, gotAud, gotKeep string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotAuth = req.Header.Get("Authorization")
		gotAud = req.URL.Query().Get("audience")
		gotKeep = req.URL.Query().Get("api-version")
		switch req.URL.Path {
		case "/ok":
			fmt.Fprint(w, `{"count":1,"value":"a.b.c"}`)
		case "/empty":
			fmt.Fprint(w, `{"value":""}`)
		case "/junk":
			fmt.Fprint(w, `<html>`)
		default:
			http.Error(w, "nope", http.StatusForbidden)
		}
	}))
	defer srv.Close()

	s := &GitHubSigner{RequestURL: srv.URL + "/ok?api-version=2.0&audience=stale", RequestToken: "tok123", Client: srv.Client()}
	sig, err := s.Sign(digest)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "bearer tok123" {
		t.Errorf("Authorization %q", gotAuth)
	}
	if gotAud != Audience(digest) {
		t.Errorf("audience %q", gotAud)
	}
	if gotKeep != "2.0" {
		t.Errorf("existing query parameter lost: %q", gotKeep)
	}
	if sig.Alg != "github-oidc" || sig.JWT != "a.b.c" || sig.KeyID != "" || sig.Sig != "" {
		t.Errorf("sig %+v", sig)
	}

	for _, path := range []string{"/fail", "/empty", "/junk"} {
		s := &GitHubSigner{RequestURL: srv.URL + path, RequestToken: "t", Client: srv.Client()}
		if _, err := s.Sign(digest); err == nil {
			t.Errorf("%s: no error", path)
		}
	}
	if _, err := (&GitHubSigner{RequestURL: "http://[::1", RequestToken: "t"}).Sign(digest); err == nil {
		t.Error("malformed URL: no error")
	}
}

func TestGitHubSignerFromEnv(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	if GitHubSignerFromEnv() != nil {
		t.Fatal("signer without env")
	}
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://x")
	if GitHubSignerFromEnv() != nil {
		t.Fatal("signer without token")
	}
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "t")
	if s := GitHubSignerFromEnv(); s == nil || s.RequestURL != "https://x" || s.RequestToken != "t" {
		t.Fatalf("got %+v", s)
	}
}

// End to end: the signer's token verifies for the record it was asked for.
func TestGitHubSignThenVerify(t *testing.T) {
	k, _ := testRSA(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c := goodClaims(testRecord("ns"))
		c["aud"] = req.URL.Query().Get("audience")
		json.NewEncoder(w).Encode(map[string]string{"value": mint(t, k, goodHeader(), c)})
	}))
	defer srv.Close()
	r := testRecord("ns")
	sign(t, &GitHubSigner{RequestURL: srv.URL, RequestToken: "t", Client: srv.Client()}, r)
	if _, err := ghVerifier(t, nil).Verify(r); err != nil {
		t.Fatal(err)
	}
}

func jwkJSON(kid string, pub *rsa.PublicKey) map[string]string {
	return map[string]string{
		"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig",
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}
}

type jwksServer struct {
	srv  *httptest.Server
	hits atomic.Int32
	mu   sync.Mutex
	keys []map[string]string
}

func newJWKSServer(t *testing.T, keys ...map[string]string) *jwksServer {
	j := &jwksServer{keys: keys}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/.well-known/jwks" {
			http.NotFound(w, req)
			return
		}
		j.hits.Add(1)
		j.mu.Lock()
		defer j.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"keys": j.keys})
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *jwksServer) set(keys ...map[string]string) {
	j.mu.Lock()
	j.keys = keys
	j.mu.Unlock()
}

func TestHTTPJWKS(t *testing.T) {
	k1, k2 := testRSA(t)
	js := newJWKSServer(t, jwkJSON("k1", &k1.PublicKey))
	issuer := js.srv.URL
	dir := t.TempDir()

	h := &HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}
	for i := 0; i < 3; i++ {
		got, err := h.Key(issuer, "k1")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Equal(&k1.PublicKey) {
			t.Fatal("wrong key")
		}
	}
	if n := js.hits.Load(); n != 1 {
		t.Fatalf("%d fetches, want 1", n)
	}
	// Trailing slash in the issuer is tolerated in the URL.
	if _, err := (&HTTPJWKS{Client: js.srv.Client()}).Key(issuer+"/", "k1"); err != nil {
		t.Fatal(err)
	}
	js.hits.Store(0)

	// A second instance with the same cache answers from disk.
	h2 := &HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}
	got, err := h2.Key(issuer, "k1")
	if err != nil || !got.Equal(&k1.PublicKey) {
		t.Fatalf("from cache: %v", err)
	}
	if n := js.hits.Load(); n != 0 {
		t.Fatalf("%d fetches, want 0", n)
	}

	// Rotation: the issuer drops k1 and publishes k2.
	js.set(jwkJSON("k2", &k2.PublicKey))
	got, err = h2.Key(issuer, "k2")
	if err != nil || !got.Equal(&k2.PublicKey) {
		t.Fatalf("new key: %v", err)
	}
	if n := js.hits.Load(); n != 1 {
		t.Fatalf("%d fetches, want 1", n)
	}
	if got, err := h2.Key(issuer, "k1"); err != nil || !got.Equal(&k1.PublicKey) {
		t.Fatalf("retired key in memory: %v", err)
	}
	// A third instance reading only the disk cache still has both keys.
	h3 := &HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}
	js.hits.Store(0)
	for kid, want := range map[string]*rsa.PublicKey{"k1": &k1.PublicKey, "k2": &k2.PublicKey} {
		got, err := h3.Key(issuer, kid)
		if err != nil || !got.Equal(want) {
			t.Fatalf("retired key %s from disk: %v", kid, err)
		}
	}
	if n := js.hits.Load(); n != 0 {
		t.Fatalf("%d fetches, want 0", n)
	}

	// Unknown kid.
	if _, err := h3.Key(issuer, "nope"); err == nil {
		t.Fatal("unknown kid returned a key")
	}
	// Keys of one issuer are not served for another.
	other := newJWKSServer(t)
	if _, err := h3.Key(other.srv.URL, "k1"); err == nil {
		t.Fatal("key of another issuer returned")
	}
	// Server errors are errors.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "x", http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, err := (&HTTPJWKS{Client: bad.Client()}).Key(bad.URL, "k1"); err == nil {
		t.Fatal("HTTP 500 returned a key")
	}
}

func TestHTTPJWKSConcurrent(t *testing.T) {
	k1, _ := testRSA(t)
	js := newJWKSServer(t, jwkJSON("k1", &k1.PublicKey))
	h := &HTTPJWKS{CacheDir: t.TempDir(), Client: js.srv.Client()}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := h.Key(js.srv.URL, "k1"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestHTTPJWKSDiskCacheIsNotWorldWritable(t *testing.T) {
	k1, _ := testRSA(t)
	js := newJWKSServer(t, jwkJSON("k1", &k1.PublicKey))
	dir := t.TempDir()
	if _, err := (&HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}).Key(js.srv.URL, "k1"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("%d cache files", len(entries))
	}
	fi, _ := entries[0].Info()
	if fi.Mode().Perm()&0o022 != 0 {
		t.Fatalf("cache file mode %o is writable by others", fi.Mode().Perm())
	}
}

func TestParseJWKS(t *testing.T) {
	k1, _ := testRSA(t)
	good := jwkJSON("k1", &k1.PublicKey)
	set := map[string]any{"keys": []any{
		good,
		map[string]string{"kty": "EC", "kid": "ec", "crv": "P-256", "x": "AA", "y": "AA"},
		map[string]string{"kty": "oct", "kid": "sym", "k": "c2VjcmV0"},
		map[string]string{"kty": "RSA", "kid": "", "n": good["n"], "e": good["e"]},
		map[string]string{"kty": "RSA", "kid": "badn", "n": "!!", "e": good["e"]},
		map[string]string{"kty": "RSA", "kid": "nonn", "e": good["e"]},
		map[string]string{"kty": "RSA", "kid": "nane", "n": good["n"]},
		map[string]string{"kty": "RSA", "kid": "huge", "n": good["n"], "e": b64([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})},
		map[string]string{"kty": "RSA", "kid": "hugeE", "n": good["n"], "e": b64([]byte{1, 0, 0, 0, 0, 0})},
	}}
	b, _ := json.Marshal(set)
	keys, err := ParseJWKS(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys["k1"] == nil || !keys["k1"].Equal(&k1.PublicKey) {
		t.Fatalf("got %v", keys)
	}
	if _, err := ParseJWKS([]byte("nope")); err == nil {
		t.Fatal("garbage parsed")
	}
}
