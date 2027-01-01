package trust

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/maskjelly/dejamo/internal/record"
)

func testRecord(isolation string) *record.Record {
	m := record.Manifest{
		Tracker: "atime",
		Files:   [][3]string{{"a", "100644", "id-a"}},
		Dirs:    [][2]string{{".", "h"}},
	}
	m.Normalize()
	return &record.Record{
		V:        record.SchemaVersion,
		Task:     "test",
		L1:       strings.Repeat("a", 64),
		Manifest: m,
		Result:   record.Result{Exit: 0, DurationMs: 5},
		Executor: record.Executor{Isolation: isolation, Platform: "linux/amd64", Version: "1", Deps: "none"},
		Origin:   record.Origin{Stage: "main", Time: "2026-01-01T00:00:00Z"},
	}
}

func mustKey(t *testing.T) *Key {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sign(t *testing.T, s Signer, r *record.Record) {
	t.Helper()
	sig, err := s.Sign(r.BodyDigest())
	if err != nil {
		t.Fatal(err)
	}
	r.Sig = sig
}

func TestKeySaveLoad(t *testing.T) {
	k := mustKey(t)
	if k.ID != KeyID(k.Pub) || len(k.ID) != 16 {
		t.Fatalf("bad key id %q", k.ID)
	}
	path := filepath.Join(t.TempDir(), "sub", "key.json")
	if err := k.Save(path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %o, want 600", fi.Mode().Perm())
	}
	got, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != k.ID || !got.Pub.Equal(k.Pub) || !got.Priv.Equal(k.Priv) {
		t.Fatal("loaded key differs")
	}

	for name, data := range map[string]string{
		"garbage":   "not json",
		"empty":     "{}",
		"badbase64": `{"private":"!!!"}`,
		"short":     `{"private":"` + base64.StdEncoding.EncodeToString([]byte("short")) + `"}`,
	} {
		if _, err := ParseKey([]byte(data)); err == nil {
			t.Errorf("%s: ParseKey accepted it", name)
		}
	}
	if _, err := LoadKey(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
		t.Errorf("LoadKey of a missing file: %v", err)
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k", "key.json")
	a, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID || !a.Priv.Equal(b.Priv) {
		t.Fatal("second call returned a different key")
	}
	// A corrupt key file is an error, not a silent replacement.
	if err := os.WriteFile(path, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(path); err == nil {
		t.Fatal("corrupt key file was accepted")
	}
}

func TestVerifySelf(t *testing.T) {
	self := mustKey(t)
	r := testRecord("view")
	sign(t, self, r)
	v := &Verifier{Self: self}
	got, err := v.Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != TierSelf {
		t.Fatalf("tier %q", got.Tier)
	}
	// Survives encoding.
	dec, err := record.Decode(r.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(dec); err != nil {
		t.Fatalf("decoded record: %v", err)
	}
}

func TestVerifyPolicyKey(t *testing.T) {
	dev := mustKey(t)
	named := mustKey(t)
	v := &Verifier{Self: mustKey(t), Policy: &Policy{Keys: []PolicyKey{
		{Pub: "not base64!"}, // skipped
		{Pub: dev.PublicString()},
		{Pub: named.PublicString(), Tier: "team", Name: "alice"},
	}}}

	r := testRecord("view")
	sign(t, dev, r)
	got, err := v.Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != TierDev || got.Signer != "key "+dev.ID {
		t.Fatalf("got %+v", got)
	}

	r = testRecord("view")
	sign(t, named, r)
	got, err = v.Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != "team" || got.Signer != "alice" {
		t.Fatalf("got %+v", got)
	}
}

func TestVerifyFailures(t *testing.T) {
	self := mustKey(t)
	v := &Verifier{Self: self}

	t.Run("unsigned", func(t *testing.T) {
		if _, err := v.Verify(testRecord("ns")); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("unknown key", func(t *testing.T) {
		r := testRecord("ns")
		sign(t, mustKey(t), r)
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("other key claims our id", func(t *testing.T) {
		r := testRecord("ns")
		sign(t, mustKey(t), r)
		r.Sig.KeyID = self.ID
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("unknown alg", func(t *testing.T) {
		r := testRecord("ns")
		sign(t, self, r)
		r.Sig.Alg = "Ed25519"
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("malformed base64", func(t *testing.T) {
		r := testRecord("ns")
		sign(t, self, r)
		r.Sig.Sig = "***" + r.Sig.Sig
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("truncated signature", func(t *testing.T) {
		r := testRecord("ns")
		sign(t, self, r)
		raw, _ := base64.StdEncoding.DecodeString(r.Sig.Sig)
		r.Sig.Sig = base64.StdEncoding.EncodeToString(raw[:ed25519.SignatureSize-1])
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("signature over raw digest without prefix", func(t *testing.T) {
		r := testRecord("ns")
		raw := ed25519.Sign(self.Priv, []byte(r.BodyDigest()))
		r.Sig = &record.Sig{Alg: "ed25519", KeyID: self.ID, Sig: base64.StdEncoding.EncodeToString(raw)}
		if _, err := v.Verify(r); err == nil {
			t.Fatal("accepted")
		}
	})
	tamper := map[string]func(r *record.Record){
		"Result.Exit":        func(r *record.Record) { r.Result.Exit = 1 },
		"manifest file id":   func(r *record.Record) { r.Manifest.Files[0][2] = "other" },
		"manifest dir":       func(r *record.Record) { r.Manifest.Dirs[0][1] = "other" },
		"manifest add file":  func(r *record.Record) { r.Manifest.Files = append(r.Manifest.Files, [3]string{"b", "100644", "x"}) },
		"manifest drop file": func(r *record.Record) { r.Manifest.Files = r.Manifest.Files[:0] },
		"L1":                 func(r *record.Record) { r.L1 = strings.Repeat("b", 64) },
		"Task":               func(r *record.Record) { r.Task = "other" },
		"Executor.Isolation": func(r *record.Record) { r.Executor.Isolation = "view" },
		"Origin.Stage":       func(r *record.Record) { r.Origin.Stage = "local" },
	}
	for name, mut := range tamper {
		t.Run("tampered "+name, func(t *testing.T) {
			r := testRecord("ns")
			sign(t, self, r)
			if _, err := v.Verify(r); err != nil {
				t.Fatalf("untampered: %v", err)
			}
			mut(r)
			if _, err := v.Verify(r); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestPolicyAccepts(t *testing.T) {
	type c struct {
		stage, tier string
		want        bool
	}
	defaults := []c{
		{"local", TierSelf, true}, {"local", TierDev, true}, {"local", TierCI, true},
		{"pr", TierCI, true}, {"pr", TierSelf, false}, {"pr", TierDev, false},
		{"queue", TierCI, true}, {"queue", TierSelf, false}, {"queue", TierDev, false},
		{"main", TierCI, true}, {"main", TierSelf, false}, {"main", TierDev, false},
		{"nightly", TierCI, false}, {"nightly", TierSelf, false}, {"", TierCI, false},
		{"local", "", false}, {"local", "team", false},
	}
	var nilPolicy *Policy
	for _, p := range []*Policy{nilPolicy, {}, {Accept: map[string][]string{}}} {
		for _, x := range defaults {
			if got := p.Accepts(x.stage, x.tier); got != x.want {
				t.Errorf("policy %+v: Accepts(%q, %q) = %v", p, x.stage, x.tier, got)
			}
		}
	}
	p := &Policy{Accept: map[string][]string{
		"pr":      {TierCI, TierDev},
		"main":    {},
		"nightly": {"team"},
	}}
	for _, x := range []c{
		{"pr", TierDev, true}, {"pr", TierCI, true}, {"pr", TierSelf, false},
		{"main", TierCI, false},
		{"nightly", "team", true}, {"nightly", TierCI, false},
		{"queue", TierCI, true}, {"queue", TierDev, false}, // falls back to defaults
		{"local", TierSelf, true},
	} {
		if got := p.Accepts(x.stage, x.tier); got != x.want {
			t.Errorf("override: Accepts(%q, %q) = %v", x.stage, x.tier, got)
		}
	}
	// The defaults must not be changed through a policy.
	if !(&Policy{}).Accepts("local", TierSelf) || (&Policy{}).Accepts("main", TierDev) {
		t.Fatal("defaults were modified")
	}
}

func TestIsolationRule(t *testing.T) {
	ci := mustKey(t)
	pol := &Policy{Keys: []PolicyKey{{Pub: ci.PublicString(), Tier: TierCI, Name: "runner"}}}
	v := &Verifier{Policy: pol}
	for iso, ok := range map[string]bool{"ns": true, "view": false, "ns-nofilter": false, "seatbelt": false, "": false, "NS": false} {
		r := testRecord(iso)
		sign(t, ci, r)
		got, err := v.Verify(r)
		if ok && (err != nil || got.Tier != TierCI) {
			t.Errorf("isolation %q: %v %+v", iso, err, got)
		}
		if !ok && err == nil {
			t.Errorf("isolation %q accepted for ci", iso)
		}
	}

	// Self records have no isolation requirement by default.
	self := mustKey(t)
	r := testRecord("view")
	sign(t, self, r)
	if _, err := (&Verifier{Self: self}).Verify(r); err != nil {
		t.Fatal(err)
	}

	// Override: ci also accepts seatbelt, and dev requires ns.
	dev := mustKey(t)
	pol2 := &Policy{
		Keys: []PolicyKey{
			{Pub: ci.PublicString(), Tier: TierCI},
			{Pub: dev.PublicString()},
		},
		Isolation: map[string][]string{TierCI: {"ns", "seatbelt"}, TierDev: {"ns"}},
	}
	v2 := &Verifier{Policy: pol2}
	for _, x := range []struct {
		k   *Key
		iso string
		ok  bool
	}{
		{ci, "seatbelt", true}, {ci, "ns", true}, {ci, "view", false},
		{dev, "ns", true}, {dev, "view", false},
	} {
		r := testRecord(x.iso)
		sign(t, x.k, r)
		_, err := v2.Verify(r)
		if (err == nil) != x.ok {
			t.Errorf("override %s/%s: err=%v", x.k.ID, x.iso, err)
		}
	}
	// An explicit empty list lifts the requirement.
	v3 := &Verifier{Policy: &Policy{Keys: pol.Keys, Isolation: map[string][]string{TierCI: {}}}}
	r = testRecord("view")
	sign(t, ci, r)
	if _, err := v3.Verify(r); err != nil {
		t.Fatalf("empty isolation list: %v", err)
	}
}

func TestConcurrentCreationAgreesOnOneKey(t *testing.T) {
	for round := 0; round < 20; round++ {
		path := filepath.Join(t.TempDir(), "sub", "key.json")
		const n = 16
		keys := make([]*Key, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				keys[i], errs[i] = LoadOrCreateKey(path)
			}()
		}
		close(start)
		wg.Wait()
		onDisk, err := LoadKey(path)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d: %v", i, errs[i])
			}
			if keys[i].ID != onDisk.ID {
				t.Fatalf("round %d: caller %d got key %s, the file holds %s", round, i, keys[i].ID, onDisk.ID)
			}
		}
		left, _ := filepath.Glob(path + ".*.tmp")
		if len(left) != 0 {
			t.Errorf("temporary files left behind: %v", left)
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	good := func() *Policy {
		return &Policy{
			Keys:   []PolicyKey{{Name: "ann", Pub: k.PublicString(), Tier: TierDev, ID: k.ID}},
			GitHub: &GitHubRule{Repository: "owner/name", Workflows: []string{"owner/name/.github/workflows/dejamo.yml@refs/heads/main"}},
			Accept: map[string][]string{"pr": {TierCI}},
		}
	}
	if err := good().Validate(); err != nil {
		t.Fatalf("a good policy is refused: %v", err)
	}
	if err := (*Policy)(nil).Validate(); err != nil {
		t.Fatalf("no policy is refused: %v", err)
	}
	cases := []struct {
		name string
		edit func(*Policy)
		want string
	}{
		{"public key that is not one", func(p *Policy) { p.Keys[0].Pub = "AAAA" }, "not a dejamo public key"},
		{"id of another key", func(p *Policy) { p.Keys[0].ID = "0123456789abcdef" }, "does not belong"},
		{"key without a tier", func(p *Policy) { p.Keys[0].Tier = "" }, "tier"},
		{"listed key posing as this machine", func(p *Policy) { p.Keys[0].Tier = TierSelf }, "self"},
		{"repository without an owner", func(p *Policy) { p.GitHub.Repository = "name" }, "owner/name"},
		{"no workflow", func(p *Policy) { p.GitHub.Workflows = nil }, "workflows"},
		{"workflow without a ref", func(p *Policy) { p.GitHub.Workflows = []string{"owner/name/.github/workflows/dejamo.yml"} }, "ref"},
		{"issuer over plain http", func(p *Policy) { p.GitHub.Issuer = "http://issuer.example" }, "https"},
		{"issuer with credentials", func(p *Policy) { p.GitHub.Issuer = "https://user:pw@issuer.example" }, "plain URL"},
		{"issuer that is no URL", func(p *Policy) { p.GitHub.Issuer = "issuer" }, "URL"},
		{"stage that does not exist", func(p *Policy) { p.Accept["merge"] = []string{TierCI} }, "unknown stage"},
		{"negative age", func(p *Policy) { p.GitHub.MaxAgeDays = -1 }, "maxAgeDays"},
	}
	for _, c := range cases {
		p := good()
		c.edit(p)
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want one mentioning %q", c.name, err, c.want)
		}
	}
	for _, issuer := range []string{"https://token.actions.githubusercontent.com", "http://127.0.0.1:8080", "http://localhost:9", "http://[::1]:9"} {
		p := good()
		p.GitHub.Issuer = issuer
		if err := p.Validate(); err != nil {
			t.Errorf("issuer %s refused: %v", issuer, err)
		}
	}
}
