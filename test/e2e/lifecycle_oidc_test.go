//go:build e2e

package e2e

// A stand-in for GitHub Actions' OIDC token service and for the issuer that
// publishes its keys. It runs in the test process; the dejamo binary reaches it
// over real HTTP, exactly as it reaches GitHub in a workflow:
//
//   - the token service answers GET <ACTIONS_ID_TOKEN_REQUEST_URL>&audience=X
//     with {"value": "<JWT>"} when the bearer token is a job's request token;
//   - the issuer serves its key set at <issuer>/.well-known/jwks.
//
// They are two servers, as on GitHub (pipelines.actions.githubusercontent.com
// and token.actions.githubusercontent.com), so a test can take the issuer
// down while jobs can still request tokens.

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	lcRepo     = "acme/widgets"
	lcRepoID   = "812734561"
	lcOwnerID  = "1928374"
	lcWorkflow = lcRepo + "/.github/workflows/dejamo.yml@refs/heads/main"
)

// lcJob is what the token service knows about one job: the claims GitHub
// would put in its tokens, and how to sign them.
type lcJob struct {
	claims map[string]any
	kid    string          // key id in the token header; empty: the issuer's
	key    *rsa.PrivateKey // signing key; nil: the issuer's
}

// lcIssuer is the stand-in token service plus issuer.
type lcIssuer struct {
	key *rsa.PrivateKey
	kid string

	tokenSrv  *httptest.Server
	issuerSrv *httptest.Server

	mu         sync.Mutex
	jobs       map[string]*lcJob // request token -> job
	published  map[string]*rsa.PublicKey
	tokens     int // tokens issued
	jwksHits   int // key set downloads
	runCounter int
}

// lcNewIssuer starts both servers. They stop when the test ends.
func lcNewIssuer(t *testing.T) *lcIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(key.PublicKey.N.Bytes())
	s := &lcIssuer{
		key:  key,
		kid:  strings.ToUpper(hex.EncodeToString(sum[:20])),
		jobs: map[string]*lcJob{},
	}
	s.published = map[string]*rsa.PublicKey{s.kid: &key.PublicKey}
	s.issuerSrv = httptest.NewServer(http.HandlerFunc(s.serveIssuer))
	s.tokenSrv = httptest.NewServer(http.HandlerFunc(s.serveToken))
	t.Cleanup(s.tokenSrv.Close)
	t.Cleanup(s.issuerSrv.Close)
	return s
}

// URL is the issuer, as the policy and the tokens' iss claim name it.
func (s *lcIssuer) URL() string { return s.issuerSrv.URL }

// stopIssuer takes the issuer off the network: its key set can no longer be
// downloaded. The token service keeps working.
func (s *lcIssuer) stopIssuer() { s.issuerSrv.Close() }

func (s *lcIssuer) counts() (tokens, jwks int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tokens, s.jwksHits
}

func (s *lcIssuer) serveIssuer(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                s.URL(),
			"jwks_uri":                              s.URL() + "/.well-known/jwks",
			"subject_types_supported":               []string{"public", "pairwise"},
			"response_types_supported":              []string{"id_token"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/.well-known/jwks":
		s.mu.Lock()
		s.jwksHits++
		type jwk struct {
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		}
		set := struct {
			Keys []jwk `json:"keys"`
		}{Keys: []jwk{}}
		for kid, pub := range s.published {
			set.Keys = append(set.Keys, jwk{
				Kty: "RSA", Alg: "RS256", Use: "sig", Kid: kid,
				N: base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			})
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(set)
	default:
		http.NotFound(w, r)
	}
}

// serveToken answers the runner's ID token request. Its path mimics the
// one GitHub hands a job in ACTIONS_ID_TOKEN_REQUEST_URL.
func (s *lcIssuer) serveToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/idtoken") {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("api-version") != "2.0" {
		http.Error(w, "api-version is required", http.StatusBadRequest)
		return
	}
	scheme, bearer, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	s.mu.Lock()
	job := s.jobs[bearer]
	s.mu.Unlock()
	if !strings.EqualFold(scheme, "bearer") || job == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	aud := r.URL.Query().Get("audience")
	if aud == "" {
		aud = "https://github.com/" + lcRepo[:strings.IndexByte(lcRepo, '/')]
	}
	jwt, err := s.mint(job, aud)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	s.tokens++
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"count": len(jwt), "value": jwt})
}

// mint signs the job's claims for one audience, RS256, the way GitHub does:
// iat now (unless the job says otherwise), nbf ten minutes earlier, exp five
// minutes later.
func (s *lcIssuer) mint(job *lcJob, aud string) (string, error) {
	claims := map[string]any{}
	for k, v := range job.claims {
		claims[k] = v
	}
	iat, ok := claims["iat"].(int64)
	if !ok {
		iat = time.Now().Unix()
	}
	jti := make([]byte, 16)
	rand.Read(jti)
	claims["iat"] = iat
	claims["nbf"] = iat - 600
	claims["exp"] = iat + 300
	claims["aud"] = aud
	claims["jti"] = fmt.Sprintf("%x-%x-%x-%x-%x", jti[0:4], jti[4:6], jti[6:8], jti[8:10], jti[10:16])
	if _, set := claims["iss"]; !set {
		claims["iss"] = s.URL()
	}
	kid, key := job.kid, job.key
	if kid == "" {
		kid = s.kid
	}
	if key == nil {
		key = s.key
	}
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := enc(map[string]string{"typ": "JWT", "alg": "RS256", "x5t": kid, "kid": kid})
	signing := head + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// lcEvent describes the GitHub event a CI job runs for.
type lcEvent struct {
	Name    string // event_name: push, pull_request, merge_group
	Ref     string
	HeadRef string
	BaseRef string
}

// lcEventFor returns the event GitHub would run a stage's job for.
func lcEventFor(stage string) lcEvent {
	switch stage {
	case "pr":
		return lcEvent{Name: "pull_request", Ref: "refs/pull/1/merge", HeadRef: "feature", BaseRef: "main"}
	case "queue":
		return lcEvent{Name: "merge_group", Ref: "refs/heads/gh-readonly-queue/main/pr-1-0000000000000000000000000000000000000000"}
	default:
		return lcEvent{Name: "push", Ref: "refs/heads/main"}
	}
}

// trustedClaims are the claims of a job of the trusted workflow on a
// GitHub-hosted runner. Tests change single claims to play someone else.
func (s *lcIssuer) trustedClaims(stage, sha string) map[string]any {
	s.mu.Lock()
	s.runCounter++
	run := 9_000_000_000 + s.runCounter
	s.mu.Unlock()
	ev := lcEventFor(stage)
	refType := "branch"
	protected := ev.Ref == "refs/heads/main"
	sub := "repo:" + lcRepo + ":ref:" + ev.Ref
	if ev.Name == "pull_request" {
		sub = "repo:" + lcRepo + ":pull_request"
	}
	return map[string]any{
		"iss":                   s.URL(),
		"sub":                   sub,
		"ref":                   ev.Ref,
		"sha":                   sha,
		"repository":            lcRepo,
		"repository_id":         lcRepoID,
		"repository_owner":      lcRepo[:strings.IndexByte(lcRepo, '/')],
		"repository_owner_id":   lcOwnerID,
		"repository_visibility": "public",
		"run_id":                fmt.Sprint(run),
		"run_number":            fmt.Sprint(s.runCounter),
		"run_attempt":           "1",
		"actor":                 "octo-dev",
		"actor_id":              "5551234",
		"triggering_actor":      "octo-dev",
		"workflow":              "ci",
		"workflow_ref":          lcRepo + "/.github/workflows/ci.yml@" + ev.Ref,
		"workflow_sha":          sha,
		"job_workflow_ref":      lcWorkflow,
		"job_workflow_sha":      strings.Repeat("ab", 20),
		"head_ref":              ev.HeadRef,
		"base_ref":              ev.BaseRef,
		"event_name":            ev.Name,
		"ref_type":              refType,
		"ref_protected":         fmt.Sprint(protected),
		"runner_environment":    "github-hosted",
	}
}

// job registers a job and returns the variables the runner gives its steps:
// the token request URL and credential, plus the GITHUB_* context dejamo reads.
//
// GITHUB_EVENT_PATH points at the event payload the runner writes; dejamo reads
// the repository's default branch from it.
func (s *lcIssuer) job(t *testing.T, j *lcJob) []string {
	t.Helper()
	cred := make([]byte, 24)
	rand.Read(cred)
	bearer := base64.RawURLEncoding.EncodeToString(cred)
	s.mu.Lock()
	s.jobs[bearer] = j
	s.mu.Unlock()
	c := j.claims
	str := func(k string) string { v, _ := c[k].(string); return v }
	repo := map[string]any{"full_name": str("repository"), "id": lcRepoID, "default_branch": "main", "private": false}
	payload := map[string]any{"repository": repo, "sender": map[string]any{"login": str("actor")}}
	switch str("event_name") {
	case "push":
		payload["ref"] = str("ref")
		payload["after"] = str("sha")
	case "pull_request":
		payload["action"] = "synchronize"
		payload["number"] = 1
		payload["pull_request"] = map[string]any{"number": 1, "head": map[string]any{"ref": str("head_ref")}, "base": map[string]any{"ref": str("base_ref")}}
	case "merge_group":
		payload["action"] = "checks_requested"
		payload["merge_group"] = map[string]any{"head_ref": str("ref"), "head_sha": str("sha"), "base_ref": "refs/heads/main"}
	}
	eventPath := filepath.Join(t.TempDir(), "event.json")
	b, _ := json.Marshal(payload)
	if err := os.WriteFile(eventPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{
		"GITHUB_EVENT_PATH=" + eventPath,
		"GITHUB_ACTIONS=true",
		"CI=true",
		"GITHUB_EVENT_NAME=" + str("event_name"),
		"GITHUB_REF=" + str("ref"),
		"GITHUB_SHA=" + str("sha"),
		"GITHUB_REPOSITORY=" + str("repository"),
		"GITHUB_RUN_ID=" + str("run_id"),
		"GITHUB_ACTOR=" + str("actor"),
		"GITHUB_SERVER_URL=https://github.com",
		"ACTIONS_ID_TOKEN_REQUEST_URL=" + s.tokenSrv.URL + "/_apis/distributedtask/hubs/Actions/plans/1d6f/jobs/7c2e/idtoken?api-version=2.0",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN=" + bearer,
	}
}
