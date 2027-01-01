// Package record defines what dejamo remembers about a task: which inputs it
// was run with (the key), which files it turned out to read (the manifest)
// and how it ended.
package record

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/maskjelly/dejamo/internal/snapshot"
)

// SchemaVersion changes whenever keys or manifests change meaning. Records
// of another version never match.
const SchemaVersion = 1

// KeyInput is everything that identifies a task before it runs. Two runs
// with equal KeyInput differ only in which files they read.
type KeyInput struct {
	V         int         `json:"v"`
	Task      string      `json:"task"`
	Run       string      `json:"run"`
	Cwd       string      `json:"cwd"`
	Files     []string    `json:"files,omitempty"` // files a split instance was given
	Scope     []string    `json:"scope"`
	Mounts    []string    `json:"mounts"`
	Existence string      `json:"existence"`
	Home      string      `json:"home"`
	Network   bool        `json:"network"`
	Env       [][2]string `json:"env"`       // name, sha256 of the value ("-" when unset)
	Always    [][3]string `json:"always"`    // path, mode, id of files that count even when unread
	Toolchain [][2]string `json:"toolchain"` // program name, sha256 of the executable ("-" when missing)
	Platform  string      `json:"platform"`  // "linux/amd64", or "any" for portable tasks
	// Setup identifies the installed dependencies: the command that installs
	// them and the files it works from.
	Setup *SetupKey `json:"setup,omitempty"`
	// Inputs is "scope" when the task is keyed on its whole scope instead
	// of on the files it was seen to read.
	Inputs string `json:"inputs,omitempty"`
}

// SetupKey is the part of a key that stands for installed dependencies.
type SetupKey struct {
	Run   string      `json:"run"`
	Files [][3]string `json:"files"` // path, mode, id
}

// Key returns the first-level key: the hash of the canonical KeyInput.
func (k KeyInput) Key() string {
	b, err := json.Marshal(k)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Manifest lists what a run depended on inside its view.
type Manifest struct {
	// Tracker says how reads were observed: "atime" when dejamo saw which
	// files were read, "none" when it could not and listed the whole scope.
	Tracker string `json:"tracker"`
	// Files holds path, mode and blob id of every file the run read.
	Files [][3]string `json:"files"`
	// Dirs holds path ("." for the root) and listing hash of every
	// directory whose set of entries the run may have depended on.
	Dirs [][2]string `json:"dirs"`
}

// Normalize sorts the manifest so that equal manifests encode equally.
func (m *Manifest) Normalize() {
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i][0] < m.Files[j][0] })
	sort.Slice(m.Dirs, func(i, j int) bool { return m.Dirs[i][0] < m.Dirs[j][0] })
	if m.Files == nil {
		m.Files = [][3]string{}
	}
	if m.Dirs == nil {
		m.Dirs = [][2]string{}
	}
}

// Digest identifies the manifest.
func (m Manifest) Digest() string {
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Shape is a manifest without content: which files a run read and which
// directories it depended on, not what was in them.
//
// A task tends to read the same set of files run after run, while what is in
// them keeps changing. So a store holds many results of few shapes, and
// finding the result for the current files does not take reading them all:
// for each shape, Fill says what a result of that shape would have to say
// about the current files, and that names the result directly.
type Shape struct {
	Tracker string   `json:"tracker"`
	Files   []string `json:"files"`
	Dirs    []string `json:"dirs"`
}

// Shape returns the manifest's shape.
func (m Manifest) Shape() Shape {
	s := Shape{Tracker: m.Tracker, Files: make([]string, len(m.Files)), Dirs: make([]string, len(m.Dirs))}
	for i, f := range m.Files {
		s.Files[i] = f[0]
	}
	for i, d := range m.Dirs {
		s.Dirs[i] = d[0]
	}
	return s
}

// Tag identifies the shape in record names.
func (s Shape) Tag() string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:tagLen/2])
}

// Fill returns the manifest a run of this shape has when every file and
// directory is as it is in sc. ok is false when sc lacks one of them: no
// result of this shape can then apply.
func (s Shape) Fill(sc *snapshot.Scoped) (m Manifest, ok bool) {
	m = Manifest{Tracker: s.Tracker, Files: make([][3]string, 0, len(s.Files)), Dirs: make([][2]string, 0, len(s.Dirs))}
	for _, p := range s.Files {
		e, found := sc.Snap.Get(p)
		if !found || !sc.Has(p) {
			return Manifest{}, false
		}
		m.Files = append(m.Files, [3]string{p, e.ModeString(), e.ID})
	}
	for _, name := range s.Dirs {
		dir := name
		if dir == "." {
			dir = ""
		}
		h, found := sc.ListingHash(dir)
		if !found {
			return Manifest{}, false
		}
		m.Dirs = append(m.Dirs, [2]string{name, h})
	}
	m.Normalize()
	return m, true
}

// Mismatch describes the first difference between a manifest and a scope.
type Mismatch struct {
	Path   string
	Reason string // "changed", "removed", "mode changed", "entries changed", "directory removed"
}

func (m *Mismatch) String() string { return m.Path + " " + m.Reason }

// Check compares the manifest with the current scope. It returns nil when
// every file the recorded run read is unchanged and every directory it
// depended on still has the same entries.
func (m Manifest) Check(sc *snapshot.Scoped) *Mismatch {
	first, _ := m.Diff(sc)
	return first
}

// Diff is Check that also counts: it returns the first difference between
// the manifest and the scope and how many entries differ in all. Of several
// results that no longer apply, the one with the fewest differences explains
// best what changed.
func (m Manifest) Diff(sc *snapshot.Scoped) (first *Mismatch, n int) {
	note := func(path, reason string) {
		if first == nil {
			first = &Mismatch{Path: path, Reason: reason}
		}
		n++
	}
	for _, f := range m.Files {
		e, ok := sc.Snap.Get(f[0])
		switch {
		case !ok || !sc.Has(f[0]):
			note(f[0], "removed")
		case e.ID != f[2]:
			note(f[0], "changed")
		case e.ModeString() != f[1]:
			note(f[0], "mode changed")
		}
	}
	for _, d := range m.Dirs {
		dir := d[0]
		if dir == "." {
			dir = ""
		}
		h, ok := sc.ListingHash(dir)
		switch {
		case !ok:
			note(d[0]+"/", "directory removed")
		case h != d[1]:
			note(d[0]+"/", "entries changed")
		}
	}
	return first, n
}

// Result is how the run ended.
type Result struct {
	Exit       int   `json:"exit"`
	DurationMs int64 `json:"durationMs"`
}

// Executor describes the environment that produced the record. It is part
// of the signed body, so a trust policy may rely on it.
type Executor struct {
	Isolation string `json:"isolation"` // "ns", "ns-nofilter" or "view"
	Platform  string `json:"platform"`  // GOOS/GOARCH of the machine that ran it
	Version   string `json:"version"`   // dejamo version
	// Deps says where installed dependencies came from: "setup" when dejamo
	// ran the setup command itself, in the same isolation as the task;
	// "host" when the work tree's own directories were used as found;
	// "none" when the task had none.
	Deps string `json:"deps,omitempty"`
}

// Origin says where and when the record was made. It is informational.
type Origin struct {
	Stage  string `json:"stage"`
	Time   string `json:"time"` // RFC 3339, UTC
	Commit string `json:"commit,omitempty"`
	Run    string `json:"run,omitempty"`   // URL or id of the CI run
	Actor  string `json:"actor,omitempty"` // who started it
}

// Sig is a signature over the record body.
type Sig struct {
	Alg   string `json:"alg"`             // "ed25519" or "github-oidc"
	KeyID string `json:"keyId,omitempty"` // ed25519: id of the signing key
	Sig   string `json:"sig,omitempty"`   // ed25519: base64 signature of the body digest
	JWT   string `json:"jwt,omitempty"`   // github-oidc: ID token whose audience is the body digest
}

// Pack names the archive of a prepared dependency environment. A record that
// carries one does not say that a check passed. It says that the setup
// command, run on the inputs its key stands for, produced an environment
// whose archive has this digest. The archive itself may then be kept anywhere,
// in a cache nobody trusts: it is used only if its digest is the one a
// trusted record names.
type Pack struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Format string `json:"format"` // "tar.zst"
}

// Record is one remembered run.
type Record struct {
	V        int      `json:"v"`
	Task     string   `json:"task"`
	L1       string   `json:"l1"`
	Manifest Manifest `json:"manifest"`
	Result   Result   `json:"result"`
	Executor Executor `json:"executor"`
	Origin   Origin   `json:"origin"`
	Pack     *Pack    `json:"pack,omitempty"`
	Sig      *Sig     `json:"sig,omitempty"`
}

// ID identifies the record's claim: the key together with the manifest and,
// for a packed environment, the archive's digest.
func (r *Record) ID() string {
	return claimID(r.L1, r.Manifest.Digest(), r.Pack)
}

func claimID(l1, manifestDigest string, pack *Pack) string {
	claim := l1 + "\n" + manifestDigest
	if pack != nil {
		claim += "\n" + pack.SHA256
	}
	sum := sha256.Sum256([]byte(claim))
	return hex.EncodeToString(sum[:])
}

// A record is stored under a name of fixed layout, all lowercase hex after
// the first letter:
//
//	r <shape: 16> <claim: 32> <time: 10> <signer: 8>
//
// The shape groups the records that can be found by the same Fill. The claim
// is the start of ID. The time, in seconds since 1970, lets stores drop old
// records without reading them. The signer keeps two parties who vouch for
// the same claim from writing over each other: a developer's record never
// replaces the one made by CI.
const (
	tagLen    = 16
	claimLen  = 32
	timeLen   = 10
	signerLen = 8
	nameLen   = 1 + tagLen + claimLen + timeLen + signerLen
)

// Name is what the record is stored under.
func (r *Record) Name() string {
	when, _ := time.Parse(time.RFC3339, r.Origin.Time)
	secs := when.Unix()
	if secs < 0 || secs >= 1<<(4*timeLen) {
		secs = 0
	}
	signer := "unsigned"
	if r.Sig != nil {
		signer = r.Sig.Alg + "\x00" + r.Sig.KeyID
	}
	sum := sha256.Sum256([]byte(signer))
	return "r" + r.Manifest.Shape().Tag() + r.ID()[:claimLen] + fmt.Sprintf("%0*x", timeLen, secs) + hex.EncodeToString(sum[:signerLen/2])
}

// Name describes a stored record by its name alone.
type Name struct {
	Name  string
	Shape string    // Shape.Tag of its manifest
	Claim string    // the start of its ID
	When  time.Time // Origin.Time, to the second
}

// ParseName takes a record name apart. ok is false for anything that is not
// one.
func ParseName(name string) (n Name, ok bool) {
	if len(name) != nameLen || name[0] != 'r' {
		return Name{}, false
	}
	for i := 1; i < len(name); i++ {
		if c := name[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return Name{}, false
		}
	}
	secs, err := strconv.ParseInt(name[1+tagLen+claimLen:1+tagLen+claimLen+timeLen], 16, 64)
	if err != nil {
		return Name{}, false
	}
	return Name{Name: name, Shape: name[1 : 1+tagLen], Claim: name[1+tagLen : 1+tagLen+claimLen], When: time.Unix(secs, 0)}, true
}

// ClaimOf returns the claim part of the name of a record with this key and
// manifest (and, for a packed environment, this archive).
func ClaimOf(l1 string, m Manifest, pack *Pack) string {
	return claimID(l1, m.Digest(), pack)[:claimLen]
}

// Expired reports whether a stored name is not worth keeping: it is not a
// record name, the record is older than keep, or it claims to be from the
// future.
func Expired(name string, now time.Time, keep time.Duration) bool {
	n, ok := ParseName(name)
	return !ok || n.When.Before(now.Add(-keep)) || n.When.After(now.Add(24*time.Hour))
}

// BodyDigest is the hash a signature covers: the whole record without its
// signature.
func (r *Record) BodyDigest() string {
	body := *r
	body.Sig = nil
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Encode serializes the record.
func (r *Record) Encode() []byte {
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return b
}

// Decode parses a record and checks that it is self-consistent.
func Decode(data []byte) (*Record, error) {
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	if r.V != SchemaVersion {
		return nil, fmt.Errorf("record: schema version %d, want %d", r.V, SchemaVersion)
	}
	if len(r.L1) != 64 {
		return nil, fmt.Errorf("record: malformed key")
	}
	return &r, nil
}
