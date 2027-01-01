package trust

import (
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

// hangingServer accepts TCP connections and never reads from or answers
// them.
type hangingServer struct {
	url      string
	accepted atomic.Int32
}

func newHangingServer(t *testing.T) *hangingServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &hangingServer{url: "http://" + ln.Addr().String()}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return s
}

// issuerRecords returns n distinct records signed with tokens from issuer.
func issuerRecords(t *testing.T, issuer string, n int) []*record.Record {
	t.Helper()
	k, _ := testRSA(t)
	out := make([]*record.Record, n)
	for i := range out {
		r := testRecord("ns")
		r.Result.DurationMs = int64(i + 1)
		c := goodClaims(r)
		c["iss"] = issuer
		out[i] = withJWT(r, mint(t, k, goodHeader(), c))
	}
	return out
}

func issuerVerifier(issuer string, jwks JWKSProvider) *Verifier {
	return &Verifier{
		Policy: &Policy{GitHub: &GitHubRule{Issuer: issuer, Repository: testRepo, Workflows: []string{testWF}}},
		JWKS:   jwks,
		Now:    func() time.Time { return testNow },
	}
}

func TestJWKSFetchTimeoutDefault(t *testing.T) {
	if jwksFetchTimeout != 10*time.Second {
		t.Fatalf("default fetch timeout %v, want 10s", jwksFetchTimeout)
	}
}

// (a) An issuer that accepts and never answers costs one deadline for the
// whole process, not one per record.
func TestHTTPJWKSHangingIssuer(t *testing.T) {
	const deadline = 200 * time.Millisecond
	hang := newHangingServer(t)
	h := &HTTPJWKS{timeout: deadline}
	v := issuerVerifier(hang.url, h)
	recs := issuerRecords(t, hang.url, 20)

	start := time.Now()
	errs := make([]error, len(recs))
	var wg sync.WaitGroup
	for i, r := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = v.Verify(r)
		}()
	}
	wg.Wait()
	concurrent := time.Since(start)
	for _, r := range recs {
		_, err := v.Verify(r)
		errs = append(errs, err)
	}
	total := time.Since(start)
	t.Logf("20 concurrent: %v; then 20 sequential: %v; total %v (deadline %v)", concurrent, total-concurrent, total, deadline)

	first := errs[0]
	for i, err := range errs {
		if err == nil {
			t.Fatalf("verification %d succeeded against a hanging issuer", i)
		}
		if !strings.Contains(err.Error(), "could not be fetched") || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatalf("verification %d: unexpected error %q", i, err)
		}
		if err.Error() != first.Error() {
			t.Fatalf("verification %d: error %q differs from the first failure %q", i, err, first)
		}
	}
	if n := hang.accepted.Load(); n != 1 {
		t.Fatalf("%d connections to the issuer, want 1", n)
	}
	if concurrent < deadline {
		t.Fatalf("concurrent verifications returned after %v, before the deadline", concurrent)
	}
	if total > 4*deadline {
		t.Fatalf("40 verifications took %v; want about one deadline (%v)", total, deadline)
	}
	if seq := total - concurrent; seq > deadline/2 {
		t.Fatalf("20 verifications after the failure took %v; want immediate", seq)
	}
}

// (b) An issuer that failed once is not asked again by the same HTTPJWKS.
func TestHTTPJWKSRemembersFailure(t *testing.T) {
	k1, _ := testRSA(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwkJSON("k1", &k1.PublicKey)}})
	}))
	defer srv.Close()

	h := &HTTPJWKS{Client: srv.Client(), CacheDir: t.TempDir()}
	_, err1 := h.Key(srv.URL, "k1")
	if err1 == nil || !strings.Contains(err1.Error(), "could not be fetched") || !strings.Contains(err1.Error(), "HTTP 503") {
		t.Fatalf("first lookup: %v", err1)
	}
	for _, kid := range []string{"k1", "k1", "other"} {
		_, err := h.Key(srv.URL, kid)
		if err == nil || err.Error() != err1.Error() {
			t.Fatalf("later lookup of %s: %v, want the first failure %v", kid, err, err1)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("issuer asked %d times, want 1", n)
	}
	// The server would now succeed: a fresh HTTPJWKS (a new process) gets
	// the key.
	if got, err := (&HTTPJWKS{Client: srv.Client()}).Key(srv.URL, "k1"); err != nil || !got.Equal(&k1.PublicKey) {
		t.Fatalf("fresh lookup: %v", err)
	}
}

// (c) A body that trickles in past the deadline is cut off, even when the
// client's own timeout is longer.
func TestHTTPJWKSSlowBodyCutOff(t *testing.T) {
	const deadline = 200 * time.Millisecond
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"keys":[`)
		w.(http.Flusher).Flush()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-req.Context().Done():
				return
			case <-tick.C:
				if _, err := w.Write([]byte(" ")); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				sent.Add(1)
			}
		}
	}))
	defer srv.Close()

	h := &HTTPJWKS{Client: &http.Client{Timeout: time.Hour}, timeout: deadline}
	start := time.Now()
	_, err := h.Key(srv.URL, "k1")
	took := time.Since(start)
	t.Logf("cut off after %v, %d trickled bytes", took, sent.Load())
	if err == nil || !strings.Contains(err.Error(), "could not be fetched") {
		t.Fatalf("got %v", err)
	}
	if took < deadline || took > 4*deadline {
		t.Fatalf("took %v, want about %v", took, deadline)
	}
	if sent.Load() == 0 {
		t.Fatal("the body never trickled; the test did not exercise a slow body")
	}
}

// (d) A hanging issuer does not hold up records of a healthy one.
func TestHTTPJWKSIssuersIndependent(t *testing.T) {
	const deadline = 600 * time.Millisecond
	k, _ := testRSA(t)
	hang := newHangingServer(t)
	healthy := newJWKSServer(t, jwkJSON(testKid, &k.PublicKey))
	h := &HTTPJWKS{Client: healthy.srv.Client(), timeout: deadline}

	hangDone := make(chan error, 1)
	go func() {
		_, err := issuerVerifier(hang.url, h).Verify(issuerRecords(t, hang.url, 1)[0])
		hangDone <- err
	}()
	for wait := time.Now(); hang.accepted.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Since(wait) > deadline {
			t.Fatal("the hanging issuer was never contacted")
		}
	}

	v := issuerVerifier(healthy.srv.URL, h)
	recs := issuerRecords(t, healthy.srv.URL, 20)
	start := time.Now()
	for i, r := range recs {
		if _, err := v.Verify(r); err != nil {
			t.Fatalf("healthy record %d: %v", i, err)
		}
	}
	took := time.Since(start)
	select {
	case err := <-hangDone:
		t.Fatalf("the hanging fetch finished (%v) before the healthy records were checked; the test proves nothing", err)
	default:
	}
	t.Logf("20 healthy records verified in %v while the other issuer hung", took)
	if took > deadline/3 {
		t.Fatalf("healthy records took %v", took)
	}
	if err := <-hangDone; err == nil || !strings.Contains(err.Error(), "could not be fetched") {
		t.Fatalf("hanging issuer: %v", err)
	}
	if n := healthy.hits.Load(); n != 1 {
		t.Fatalf("healthy issuer asked %d times, want 1", n)
	}
}

func TestHTTPJWKSCacheWrittenPrivate(t *testing.T) {
	k1, _ := testRSA(t)
	js := newJWKSServer(t, jwkJSON("k1", &k1.PublicKey))
	dir := t.TempDir()
	path := jwksCachePath(dir, js.srv.URL)
	// A file left by an older version with mode 0644 is replaced by a 0600
	// one.
	if err := os.WriteFile(path, []byte(`{"keys":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (&HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}).Key(js.srv.URL, "k1"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode %v, want regular 0600", fi.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// A cache file that someone other than this user could have written is
// ignored: the keys come from the issuer.
func TestHTTPJWKSCacheIgnoredWhenUnsafe(t *testing.T) {
	real, planted := testRSA(t)
	plantedSet, _ := json.Marshal(map[string]any{"keys": []any{jwkJSON("k1", &planted.PublicKey)}})

	cases := map[string]func(t *testing.T, path string){
		"group writable": func(t *testing.T, path string) { writeMode(t, path, plantedSet, 0o620) },
		"other writable": func(t *testing.T, path string) { writeMode(t, path, plantedSet, 0o602) },
		"symlink": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "elsewhere.json")
			writeMode(t, target, plantedSet, 0o600)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			js := newJWKSServer(t, jwkJSON("k1", &real.PublicKey))
			dir := t.TempDir()
			plant(t, jwksCachePath(dir, js.srv.URL))
			got, err := (&HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}).Key(js.srv.URL, "k1")
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(&real.PublicKey) {
				t.Fatal("the planted cache file supplied the key")
			}
			if n := js.hits.Load(); n != 1 {
				t.Fatalf("issuer asked %d times, want 1", n)
			}
		})
	}

	// Readable by others but writable only by the owner: used.
	t.Run("0644 is used", func(t *testing.T) {
		js := newJWKSServer(t)
		dir := t.TempDir()
		set, _ := json.Marshal(map[string]any{"keys": []any{jwkJSON("k1", &real.PublicKey)}})
		writeMode(t, jwksCachePath(dir, js.srv.URL), set, 0o644)
		got, err := (&HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}).Key(js.srv.URL, "k1")
		if err != nil || !got.Equal(&real.PublicKey) {
			t.Fatalf("got %v", err)
		}
		if n := js.hits.Load(); n != 0 {
			t.Fatalf("issuer asked %d times, want 0", n)
		}
	})
}

// writeMode writes data to path with exactly mode perm, whatever the umask.
func writeMode(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

// Lookups for an issuer that answer from the disk cache for one key id still
// reach the issuer for another.
func TestHTTPJWKSDiskHitThenOtherKid(t *testing.T) {
	k1, k2 := testRSA(t)
	js := newJWKSServer(t, jwkJSON("k1", &k1.PublicKey), jwkJSON("k2", &k2.PublicKey))
	dir := t.TempDir()
	set, _ := json.Marshal(map[string]any{"keys": []any{jwkJSON("k1", &k1.PublicKey)}})
	writeMode(t, jwksCachePath(dir, js.srv.URL), set, 0o600)
	h := &HTTPJWKS{CacheDir: dir, Client: js.srv.Client()}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		kid, want := "k1", &k1.PublicKey
		if i%2 == 1 {
			kid, want = "k2", &k2.PublicKey
		}
		wg.Add(1)
		go func(kid string, want *rsa.PublicKey) {
			defer wg.Done()
			got, err := h.Key(js.srv.URL, kid)
			if err != nil || !got.Equal(want) {
				t.Errorf("%s: %v", kid, err)
			}
		}(kid, want)
	}
	wg.Wait()
	if n := js.hits.Load(); n != 1 {
		t.Fatalf("issuer asked %d times, want 1", n)
	}
}

// A redirect is a failed fetch: keys come only from the issuer in the policy.
func TestHTTPJWKSRefusesRedirect(t *testing.T) {
	k, _ := testRSA(t)
	elsewhere := newJWKSServer(t, jwkJSON(testKid, &k.PublicKey))
	var hits atomic.Int32
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		http.Redirect(w, req, elsewhere.srv.URL+"/.well-known/jwks", http.StatusFound)
	}))
	defer issuer.Close()

	h := &HTTPJWKS{Client: issuer.Client(), CacheDir: t.TempDir()}
	v := issuerVerifier(issuer.URL, h)
	recs := issuerRecords(t, issuer.URL, 3)
	_, err1 := v.Verify(recs[0])
	if err1 == nil || !strings.Contains(err1.Error(), "could not be fetched") || !strings.Contains(err1.Error(), "HTTP 302") {
		t.Fatalf("redirected issuer: %v", err1)
	}
	for _, r := range recs[1:] {
		if _, err := v.Verify(r); err == nil || err.Error() != err1.Error() {
			t.Fatalf("later record: %v, want the first failure", err)
		}
	}
	if n := elsewhere.hits.Load(); n != 0 {
		t.Fatalf("redirect target contacted %d times", n)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("issuer asked %d times, want 1", n)
	}
}

// After a successful fetch, unknown key ids do not cause more requests.
func TestHTTPJWKSUnknownKidsAskOnce(t *testing.T) {
	k, _ := testRSA(t)
	js := newJWKSServer(t, jwkJSON(testKid, &k.PublicKey))
	h := &HTTPJWKS{Client: js.srv.Client(), CacheDir: t.TempDir()}
	v := issuerVerifier(js.srv.URL, h)
	recs := make([]*record.Record, 20)
	for i := range recs {
		r := testRecord("ns")
		r.Result.DurationMs = int64(i + 1)
		c := goodClaims(r)
		c["iss"] = js.srv.URL
		hd := goodHeader()
		hd["kid"] = fmt.Sprintf("unknown-%d", i)
		recs[i] = withJWT(r, mint(t, k, hd, c))
	}
	var wg sync.WaitGroup
	for i, r := range recs {
		if i < 10 { // half concurrently, half one after another
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := v.Verify(r); err == nil || !strings.Contains(err.Error(), "not published by the issuer") {
					t.Errorf("record %d: %v", i, err)
				}
			}()
		}
	}
	wg.Wait()
	for _, r := range recs[10:] {
		if _, err := v.Verify(r); err == nil || !strings.Contains(err.Error(), "not published by the issuer") {
			t.Fatalf("got %v", err)
		}
	}
	if n := js.hits.Load(); n != 1 {
		t.Fatalf("issuer asked %d times, want 1", n)
	}
	// The published key still verifies, from memory.
	if _, err := v.Verify(issuerRecords(t, js.srv.URL, 1)[0]); err != nil {
		t.Fatal(err)
	}
	if n := js.hits.Load(); n != 1 {
		t.Fatalf("issuer asked %d times, want 1", n)
	}
}
