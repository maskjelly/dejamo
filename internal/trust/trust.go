// Package trust decides whose records count. A record is only as good as
// the party that signed it, so every lookup verifies the signature and maps
// the signer to a tier; each stage of the pipeline accepts a set of tiers.
package trust

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
)

// Tiers. A tier is never read from a record; it is derived from the verified
// signer by the policy.
const (
	TierSelf = "self" // this machine's own key
	TierDev  = "dev"  // a developer or agent key listed in the policy
	TierCI   = "ci"   // an isolated runner the policy trusts
)

// Key is a local ed25519 signing key.
type Key struct {
	ID   string
	Priv ed25519.PrivateKey
	Pub  ed25519.PublicKey
}

type keyFile struct {
	ID   string `json:"id"`
	Priv string `json:"private"`
	Pub  string `json:"public"`
}

// KeyID derives the id of a public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// GenerateKey creates a new signing key.
func GenerateKey() (*Key, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Key{ID: KeyID(pub), Priv: priv, Pub: pub}, nil
}

// PublicString renders the public key the way policies store it.
func (k *Key) PublicString() string { return base64.StdEncoding.EncodeToString(k.Pub) }

// Save writes the key to path, readable by the owner only.
func (k *Key) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(keyFile{ID: k.ID, Priv: base64.StdEncoding.EncodeToString(k.Priv), Pub: k.PublicString()}, "", "  ")
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// LoadKey reads a key written by Save. The file must be a regular file (not
// a symbolic link) owned by the current user, and neither readable nor
// writable by group or others: anyone who can read it can sign as this
// machine, and anyone who can replace it decides which key this machine
// trusts as itself. A file that fails these checks is refused, not repaired.
func LoadKey(path string) (*Key, error) {
	b, err := readPrivateFile(path, 0o077)
	if err != nil {
		return nil, err
	}
	return ParseKey(b)
}

// fileProblem says why a file dejamo keeps private was refused.
type fileProblem struct {
	path string
	what string
	fix  problemFix
}

type problemFix int

const (
	fixMode    problemFix = iota // chmod is enough
	fixReplace                   // not a regular file
	fixOwner                     // owned by someone else
)

func (p *fileProblem) Error() string {
	var fix string
	switch p.fix {
	case fixOwner:
		fix = "replace it with a copy owned by you, then run: chmod 600 " + p.path
	case fixReplace:
		fix = "replace it with a regular file, then run: chmod 600 " + p.path
	default:
		fix = "run: chmod 600 " + p.path
	}
	return fmt.Sprintf("%s %s; dejamo refuses to use it. To fix, %s", p.path, p.what, fix)
}

// ParseKey parses the content of a key file.
func ParseKey(b []byte) (*Key, error) {
	var kf keyFile
	if err := json.Unmarshal(b, &kf); err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	priv, err := base64.StdEncoding.DecodeString(kf.Priv)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return nil, errors.New("signing key: malformed private key")
	}
	k := &Key{Priv: ed25519.PrivateKey(priv)}
	k.Pub = k.Priv.Public().(ed25519.PublicKey)
	k.ID = KeyID(k.Pub)
	return k, nil
}

// LoadOrCreateKey returns the key at path, creating it when missing.
func LoadOrCreateKey(path string) (*Key, error) {
	k, err := LoadKey(path)
	if err == nil {
		return k, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	k, err = GenerateKey()
	if err != nil {
		return nil, err
	}
	// Several callers may get here together, in one process or in many.
	// Whichever links its file into place first wins and everyone adopts
	// that key: with two keys, one caller would sign results the machine can
	// no longer verify. So the key returned is always the one read back from
	// path, never the one generated here.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	if err := k.Save(tmp); err != nil {
		return nil, err
	}
	if err := os.Link(tmp, path); err != nil && !os.IsExist(err) {
		return nil, err
	}
	return LoadKey(path)
}

// Signer signs record bodies.
type Signer interface {
	Sign(bodyDigest string) (*record.Sig, error)
	Describe() string
}

// Sign signs with the local key.
func (k *Key) Sign(bodyDigest string) (*record.Sig, error) {
	sig := ed25519.Sign(k.Priv, []byte(signedMessage(bodyDigest)))
	return &record.Sig{Alg: "ed25519", KeyID: k.ID, Sig: base64.StdEncoding.EncodeToString(sig)}, nil
}

// Describe names the signer.
func (k *Key) Describe() string { return "key " + k.ID }

func signedMessage(bodyDigest string) string { return "dejamo:v1:" + bodyDigest }

// Audience is the audience an OIDC token must carry to sign bodyDigest.
func Audience(bodyDigest string) string { return signedMessage(bodyDigest) }

// PolicyKey is a public key a policy trusts.
type PolicyKey struct {
	ID   string `json:"id,omitempty"`
	Pub  string `json:"public"`
	Tier string `json:"tier"`
	Name string `json:"name,omitempty"`
}

// GitHubRule trusts records signed with GitHub Actions ID tokens.
type GitHubRule struct {
	// Issuer of the tokens. Empty means github.com.
	Issuer string `json:"issuer,omitempty"`
	// Repository whose runs may sign, as "owner/name".
	Repository string `json:"repository"`
	// Workflows lists the job_workflow_ref values that may sign, for example
	// "owner/name/.github/workflows/dejamo.yml@refs/heads/main". The ref part
	// pins the trusted copy of the workflow: a pull request that edits the
	// file gets a different job_workflow_ref and is not trusted.
	Workflows []string `json:"workflows"`
	// Runners lists the accepted values of the runner_environment claim.
	// Default: ["github-hosted"]. Add "self-hosted" to accept such runners.
	Runners []string `json:"runners,omitempty"`
	// MaxAgeDays bounds how old a token may be. Zero means 30.
	MaxAgeDays int `json:"maxAgeDays,omitempty"`
	// Tier given to these records. Empty means "ci".
	Tier string `json:"tier,omitempty"`
}

// Policy is the trust configuration of a repository.
type Policy struct {
	Keys   []PolicyKey `json:"keys,omitempty"`
	GitHub *GitHubRule `json:"github,omitempty"`
	// Accept maps a stage to the tiers whose records it reuses.
	Accept map[string][]string `json:"accept,omitempty"`
	// Isolation maps a tier to the isolation levels its records must have
	// been produced under. A tier without an entry accepts any.
	Isolation map[string][]string `json:"isolation,omitempty"`
	// Deps maps a tier to the ways its records' dependencies may have been
	// provided: "setup", "host" or "none". A tier without an entry accepts
	// any.
	Deps map[string][]string `json:"deps,omitempty"`
}

// Stages are the points of a change's life at which results are looked up.
var Stages = []string{"local", "pr", "queue", "main"}

// Validate reports the first mistake in a policy. A policy with a mistake is
// refused as a whole: guessing what was meant could trust more than intended.
func (p *Policy) Validate() error {
	if p == nil {
		return nil
	}
	for i, k := range p.Keys {
		label := k.Name
		if label == "" {
			label = fmt.Sprintf("number %d", i+1)
		}
		raw, err := base64.StdEncoding.DecodeString(k.Pub)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return fmt.Errorf("key %s: \"public\" is not a dejamo public key (see `dejamo key`)", label)
		}
		if k.ID != "" && k.ID != KeyID(ed25519.PublicKey(raw)) {
			return fmt.Errorf("key %s: \"id\" %s does not belong to its public key, whose id is %s", label, k.ID, KeyID(ed25519.PublicKey(raw)))
		}
		if k.Tier == "" {
			return fmt.Errorf("key %s: needs a \"tier\", for example \"dev\"", label)
		}
		if k.Tier == TierSelf {
			return fmt.Errorf("key %s: tier \"self\" stands for the key of the machine that is running; give a listed key another tier, for example \"dev\"", label)
		}
	}
	if g := p.GitHub; g != nil {
		if owner, name, ok := strings.Cut(g.Repository, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return fmt.Errorf("github: \"repository\" must be \"owner/name\", got %q", g.Repository)
		}
		if len(g.Workflows) == 0 {
			return errors.New("github: \"workflows\" must list at least one workflow, such as \"owner/name/.github/workflows/dejamo.yml@refs/heads/main\"")
		}
		for _, w := range g.Workflows {
			if file, ref, ok := strings.Cut(w, "@"); !ok || file == "" || ref == "" {
				return fmt.Errorf("github: workflow %q must be a path and a ref, such as \"owner/name/.github/workflows/dejamo.yml@refs/heads/main\"", w)
			}
		}
		if g.Issuer != "" {
			if err := checkIssuer(g.Issuer); err != nil {
				return fmt.Errorf("github: \"issuer\": %w", err)
			}
		}
		if g.MaxAgeDays < 0 {
			return errors.New("github: \"maxAgeDays\" cannot be negative")
		}
		if g.Tier == TierSelf {
			return errors.New("github: tier \"self\" stands for the key of the machine that is running")
		}
	}
	for stage, tiers := range p.Accept {
		known := false
		for _, s := range Stages {
			known = known || s == stage
		}
		if !known {
			return fmt.Errorf("accept: unknown stage %q (stages are %s)", stage, strings.Join(Stages, ", "))
		}
		for _, t := range tiers {
			if t == "" {
				return fmt.Errorf("accept: stage %q lists an empty tier", stage)
			}
		}
	}
	return nil
}

// checkIssuer accepts https issuers, and plain http only on this machine,
// where no one can stand between dejamo and the issuer.
func checkIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not a URL", issuer)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q must be a plain URL without credentials, query or fragment", issuer)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("%q must use https", issuer)
}

// DefaultAccept is used for stages the policy does not mention: a machine
// reuses its own results locally, and every shared stage reuses only what an
// isolated runner produced.
var DefaultAccept = map[string][]string{
	"local": {TierSelf, TierDev, TierCI},
	"pr":    {TierCI},
	"queue": {TierCI},
	"main":  {TierCI},
}

// DefaultIsolation requires namespace isolation for the ci tier.
var DefaultIsolation = map[string][]string{TierCI: {"ns"}}

// DefaultDeps keeps the ci tier to dependencies that dejamo's own sandboxed
// setup installed. Directories that were merely found in the work tree were
// produced by commands dejamo did not watch.
var DefaultDeps = map[string][]string{TierCI: {"setup", "none"}}

// Accepts reports whether stage reuses records of tier.
func (p *Policy) Accepts(stage, tier string) bool {
	tiers, ok := p.acceptFor(stage)
	if !ok {
		return false
	}
	for _, t := range tiers {
		if t == tier {
			return true
		}
	}
	return false
}

func (p *Policy) acceptFor(stage string) ([]string, bool) {
	if p != nil && p.Accept != nil {
		if t, ok := p.Accept[stage]; ok {
			return t, true
		}
	}
	t, ok := DefaultAccept[stage]
	return t, ok
}

func (p *Policy) isolationFor(tier string) []string {
	if p != nil && p.Isolation != nil {
		if l, ok := p.Isolation[tier]; ok {
			return l
		}
	}
	return DefaultIsolation[tier]
}

func (p *Policy) depsFor(tier string) []string {
	if p != nil && p.Deps != nil {
		if l, ok := p.Deps[tier]; ok {
			return l
		}
	}
	return DefaultDeps[tier]
}

// Verdict is the outcome of verifying a record.
type Verdict struct {
	Tier   string
	Signer string // human description of who signed
}

// Verifier checks record signatures against a policy.
type Verifier struct {
	Policy *Policy
	Self   *Key         // this machine's key; may be nil
	JWKS   JWKSProvider // source of OIDC signing keys; may be nil when no GitHub rule is set
	Now    func() time.Time
}

// Verify checks the record's signature and returns the signer's tier.
func (v *Verifier) Verify(r *record.Record) (Verdict, error) {
	if r.Sig == nil {
		return Verdict{}, errors.New("unsigned")
	}
	digest := r.BodyDigest()
	var verdict Verdict
	switch r.Sig.Alg {
	case "ed25519":
		sig, err := base64.StdEncoding.DecodeString(r.Sig.Sig)
		if err != nil {
			return Verdict{}, errors.New("malformed signature")
		}
		pub, tier, name := v.lookupKey(r.Sig.KeyID)
		if pub == nil {
			return Verdict{}, fmt.Errorf("unknown key %s", r.Sig.KeyID)
		}
		if !ed25519.Verify(pub, []byte(signedMessage(digest)), sig) {
			return Verdict{}, errors.New("bad signature")
		}
		verdict = Verdict{Tier: tier, Signer: name}
	case "github-oidc":
		if v.Policy == nil || v.Policy.GitHub == nil {
			return Verdict{}, errors.New("no GitHub rule in the trust policy")
		}
		claims, err := verifyGitHubToken(r.Sig.JWT, Audience(digest), v.Policy.GitHub, v.JWKS, v.now())
		if err != nil {
			return Verdict{}, err
		}
		tier := v.Policy.GitHub.Tier
		if tier == "" {
			tier = TierCI
		}
		verdict = Verdict{Tier: tier, Signer: claims.describe()}
	default:
		return Verdict{}, fmt.Errorf("unknown signature algorithm %q", r.Sig.Alg)
	}
	if need := v.Policy.isolationFor(verdict.Tier); len(need) > 0 {
		ok := false
		for _, lvl := range need {
			if lvl == r.Executor.Isolation {
				ok = true
			}
		}
		if !ok {
			return Verdict{}, fmt.Errorf("tier %s needs isolation %s, record has %q", verdict.Tier, strings.Join(need, " or "), r.Executor.Isolation)
		}
	}
	if need := v.Policy.depsFor(verdict.Tier); len(need) > 0 {
		ok := false
		for _, d := range need {
			if d == r.Executor.Deps {
				ok = true
			}
		}
		if !ok {
			return Verdict{}, fmt.Errorf("tier %s needs dependencies from %s, record has %q", verdict.Tier, strings.Join(need, " or "), r.Executor.Deps)
		}
	}
	return verdict, nil
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verifier) lookupKey(id string) (ed25519.PublicKey, string, string) {
	if v.Policy != nil {
		for _, pk := range v.Policy.Keys {
			raw, err := base64.StdEncoding.DecodeString(pk.Pub)
			if err != nil || len(raw) != ed25519.PublicKeySize {
				continue
			}
			pub := ed25519.PublicKey(raw)
			if KeyID(pub) != id {
				continue
			}
			name := pk.Name
			if name == "" {
				name = "key " + id
			}
			tier := pk.Tier
			if tier == "" {
				tier = TierDev
			}
			return pub, tier, name
		}
	}
	if v.Self != nil && v.Self.ID == id {
		return v.Self.Pub, TierSelf, "this machine"
	}
	return nil, "", ""
}
