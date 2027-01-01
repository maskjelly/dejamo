// Package engine plans and runs tasks: it freezes the repository, looks up
// which tasks already have a trusted result for exactly the files they read,
// runs the rest in private views and records what they read.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maskjelly/dejamo/internal/config"
	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/record"
	"github.com/maskjelly/dejamo/internal/sandbox"
	"github.com/maskjelly/dejamo/internal/snapshot"
	"github.com/maskjelly/dejamo/internal/store"
	"github.com/maskjelly/dejamo/internal/trust"
	"github.com/maskjelly/dejamo/internal/view"
)

// Stages of a change's life. Each stage accepts records from a set of trust
// tiers; see the trust package.
var Stages = []string{"local", "pr", "queue", "main"}

// Options configure one invocation.
type Options struct {
	Root     string   // repository root
	Stage    string   // one of Stages
	Tasks    []string // task names; empty means all
	Jobs     int      // job slots; 0 means the number of CPUs
	TreeRev  string   // plan this commit's tree instead of the work tree; never executes
	PlanOnly bool     // look up, do not execute
	Force    bool     // execute even when a trusted result exists
	// Remover is a command that removes a directory tree while no run is
	// active. It is started detached, with the lock file runs hold and the
	// directory as two more arguments. Without one, rm removes the tree
	// straight away.
	Remover   []string
	Isolation string // "auto", "view" or "ns"
	Deps      string // "auto", "host" or "setup": where tasks' dependencies come from
	Keep      bool   // keep views after the run, for debugging
	EnvCache  string // directory for packed dependency environments; empty turns them off
	EnvOnly   bool   // only work out which dependency environment the content needs
	Shard     int    // 1-based shard to execute, with ShardN
	ShardN    int    // number of shards; 0 disables sharding
	PolicyRev string // read the trust policy from this revision instead of the work tree
	// ExpectTools, when set, is the ToolsLine of the run this one belongs
	// to. A run whose programs differ stops before it does anything.
	ExpectTools string
	Stores      []string // store specs that replace the configured ones
	Version     string   // dejamo version, recorded in results
	Progress    func(Event)
	// Signer overrides the signer chosen from the environment. Tests use it.
	Signer trust.Signer
	// JWKS overrides the source of OIDC issuer keys. Tests use it.
	JWKS trust.JWKSProvider
}

// Event reports progress while a run is under way.
type Event struct {
	Kind    string // "snapshot", "planned", "start", "done"
	Outcome *Outcome
	Report  *Report
}

// Outcome statuses.
const (
	StatusHit     = "hit"     // a trusted result exists; nothing ran
	StatusPassed  = "passed"  // ran and exited 0
	StatusFailed  = "failed"  // ran and exited non-zero
	StatusMiss    = "miss"    // would run (plan only)
	StatusSkipped = "skipped" // not run: a needed task failed
	StatusOther   = "other"   // not run: belongs to another shard
	StatusError   = "error"   // could not be run
)

// Outcome is what happened to one task instance.
type Outcome struct {
	Name     string
	Task     string
	Run      string // the command line
	Cwd      string // its working directory, relative to the repository root
	Index    int    // position among all task instances of the run; decides the shard
	Key      string
	Status   string
	Why      string         // why no stored result applied
	Record   *record.Record // the result reused or produced
	Signer   string         // for a hit: who vouched for it
	Tier     string         // for a hit: the signer's tier
	Duration time.Duration  // how long it ran
	Saved    time.Duration  // for a hit: how long the reused run took
	Exit     int
	LogPath  string
	Read     int // files the run read
	Scope    int // files the run could see
	Err      error
}

// Report is the result of an invocation.
type Report struct {
	Stage      string
	Source     string // what was frozen
	Files      int    // files in the snapshot
	Isolation  string
	Deps       string // where dependencies came from: "setup", "host" or "none"
	Tracker    string // "atime" or "none" once the work tree was frozen; empty when nothing ran
	SnapshotMs int64  // finding out what the content is
	FreezeMs   int64  // copying the work tree, when something had to run
	LookupMs   int64
	SetupMs    int64
	Wall       time.Duration
	Setup      *Outcome // the dependency install, when this run performed one
	Outcomes   []*Outcome
	Warnings   []string
	PlanOnly   bool
	Kept       string // with Options.Keep: the directory holding the private copies
	EnvID      string // with Options.EnvOnly: the dependency environment, empty without a setup command
	// Packs lists, with Options.EnvOnly, the digests of the archives that
	// records trusted at this stage name for the environment, newest first.
	Packs []string
	Pack  *PackInfo // what happened to the packed environment, if anything
	// Tools holds name and identity of the programs that are part of the
	// keys of this run.
	Tools [][2]string
	// Policy says where the trust policy came from when that is not the
	// work tree: a commit id.
	Policy string
}

// Counts returns how many outcomes have each status.
func (r *Report) Counts() map[string]int {
	c := map[string]int{}
	for _, o := range r.Outcomes {
		c[o.Status]++
	}
	return c
}

// OK reports whether the run leaves nothing failed or unverified.
func (r *Report) OK() bool {
	for _, o := range r.Outcomes {
		switch o.Status {
		case StatusHit, StatusPassed:
		case StatusOther:
			if !r.PlanOnly {
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

// Home returns dejamo's per-user cache directory.
func Home() string {
	if h := os.Getenv("DEJAMO_HOME"); h != "" {
		return h
	}
	if c, err := os.UserCacheDir(); err == nil {
		return filepath.Join(c, "dejamo")
	}
	return filepath.Join(os.TempDir(), "dejamo")
}

// KeyPath returns where this machine's signing key lives.
func KeyPath() string {
	if p := os.Getenv("DEJAMO_KEY_FILE"); p != "" {
		return p
	}
	if c, err := os.UserConfigDir(); err == nil {
		return filepath.Join(c, "dejamo", "key.json")
	}
	return filepath.Join(Home(), "key.json")
}

type node struct {
	inst    config.Instance
	key     record.KeyInput
	sc      *snapshot.Scoped
	outcome *Outcome
	deps    []*node
	done    chan struct{}
	run     bool
	expect  time.Duration // how long the task took last time
	timed   bool          // whether expect is known
	rank    int           // place in the order tasks start in: lower starts first
}

type engine struct {
	o          Options
	cfg        *config.File
	policy     *trust.Policy
	allowedEnv map[string]bool // names the trusted revision declares; nil when the work tree is trusted
	snap       *snapshot.Snapshot
	skip       func(string) bool // paths the snapshot leaves out: the dependency directories
	store      store.Store       // every store, for lookups
	stores     *store.Multi      // the same, as what it is
	local      store.Store       // this machine's own store
	share      bool              // whether results go to the shared stores too
	verifier   *trust.Verifier
	signer     trust.Signer
	runner     sandbox.Runner
	runDir     string
	logDir     string
	stateDir   string
	mountNames map[string]bool
	mountRoot  string   // where the dependency directories live
	mountDirs  []string // repository-relative dependency directories
	deps       string   // "setup", "host" or "none"
	escapes    []string // repository directories that dependencies link back into
	exposed    []string // host paths tasks may read under namespace isolation
	tools      *toolbox // identities of the programs commands name
	setupKey   *record.SetupKey
	// policyDefault delivers the trust policy of the remote's default
	// branch, read while the snapshot is taken; nil when the policy is
	// already known.
	policyDefault chan defaultTrust
	envLock       *os.File // held while this run uses an environment nobody else may touch
	tracker       bool
	report        *Report

	mu     sync.Mutex
	scopes map[string]*snapshot.Scoped
	always map[string][][3]string
	protos map[*snapshot.Scoped]*prototype
	// scopeMounts caches mountsFor.
	scopeMounts map[*snapshot.Scoped][]string
	// noTreeClone is set once copying a whole view in one call has failed,
	// so that the remaining views are built file by file without trying.
	noTreeClone atomic.Bool
	// copying lets one task at a time copy a prototype.
	copying *slots
}

// prototype is the view of one scope that task views are copied from.
type prototype struct {
	once sync.Once
	dir  string
	v    *view.View
	err  error
}

// Run executes one invocation.
func Run(ctx context.Context, o Options) (*Report, error) {
	start := time.Now()
	if o.Stage == "" {
		o.Stage = "local"
	}
	if !contains(Stages, o.Stage) {
		return nil, fmt.Errorf("unknown stage %q (want %s)", o.Stage, strings.Join(Stages, ", "))
	}
	switch o.Deps {
	case "":
		o.Deps = "auto"
	case "auto", "host", "setup":
	default:
		return nil, fmt.Errorf("unknown deps %q (want auto, host or setup)", o.Deps)
	}
	if o.Jobs <= 0 {
		o.Jobs = runtime.NumCPU()
	}
	planOnly := o.PlanOnly || o.TreeRev != ""
	if len(o.Remover) > 0 {
		remover.Store(&o.Remover)
	}
	e := &engine{o: o, scopes: map[string]*snapshot.Scoped{}, always: map[string][][3]string{}, protos: map[*snapshot.Scoped]*prototype{}, scopeMounts: map[*snapshot.Scoped][]string{}, copying: newSlots(1)}
	e.report = &Report{Stage: o.Stage, PlanOnly: planOnly}

	if err := e.loadConfig(); err != nil {
		return nil, err
	}
	if err := e.checkEnvNames(); err != nil {
		return nil, err
	}
	common, err := gitx.CommonDir(o.Root)
	if err != nil {
		return nil, err
	}
	e.stateDir = filepath.Join(common, "dejamo")
	e.mountNames = map[string]bool{}
	for _, m := range e.cfg.Mounts {
		e.mountNames[m] = true
	}
	e.skip = func(p string) bool {
		for _, part := range strings.Split(p, "/") {
			if e.mountNames[part] {
				return true
			}
		}
		return false
	}

	// Find out what the content is. A commit's tree names it exactly. For a
	// work tree git's index does, at the cost of two git commands; the files
	// are copied and read later, and only if something has to run.
	snapStart := time.Now()
	if o.TreeRev != "" {
		e.snap, err = snapshot.FromTree(o.Root, o.TreeRev, e.skip)
	} else {
		e.snap, err = snapshot.FromStatus(o.Root, e.skip)
	}
	if err != nil {
		return nil, err
	}
	e.report.SnapshotMs = time.Since(snapStart).Milliseconds()

	// Stores, keys and the runner.
	if err := e.openStores(); err != nil {
		return nil, err
	}
	defer e.closeStores()
	defer e.releaseEnv()
	e.settlePolicy()
	self, err := trust.LoadOrCreateKey(KeyPath())
	if err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	jwks := o.JWKS
	if jwks == nil {
		h := &trust.HTTPJWKS{}
		if o.Stage == "local" {
			// Only a developer's own machine keeps issuer keys on disk. A
			// shared stage always asks the issuer, so nothing left behind
			// by an earlier job can vouch for a record.
			h.CacheDir = Home()
		}
		jwks = h
	}
	e.verifier = &trust.Verifier{Policy: e.policy, Self: self, JWKS: jwks}
	e.signer = o.Signer
	e.share = true
	if e.signer == nil {
		if gh := trust.GitHubSignerFromEnv(); gh != nil && o.Stage != "local" {
			e.signer = gh
		} else {
			e.signer = self
			if o.Stage != "local" && !planOnly {
				// A pull request from a fork, for example: the job may not
				// request ID tokens, so nobody else could trust its results.
				e.share = false
				e.warn("this job cannot request ID tokens, so its results stay on this machine and later stages run the tasks again")
			}
		}
	}
	if !planOnly {
		if e.runner, err = sandbox.Select(o.Isolation); err != nil {
			return nil, err
		}
		e.report.Isolation = e.runner.Name()
		if sandbox.Namespaced(e.runner) && e.cfg.Home == "host" {
			return nil, errors.New(`home: "host" cannot be combined with namespace isolation: an isolated task never sees the real home directory`)
		}
	}
	var hashes *hashCache
	if o.Stage == "local" {
		hashes = &hashCache{path: filepath.Join(Home(), "tools.json")}
		defer hashes.save()
	}
	e.tools = newToolbox(o.Root, hashes)
	if o.EnvOnly {
		if e.identifySetup(); e.setupKey != nil && o.Deps != "host" {
			var l1 string
			l1, e.report.EnvID = e.envKey()
			e.report.Packs = e.trustedPacks(l1)
		}
		e.report.Tools = e.tools.all()
		e.report.Wall = time.Since(start)
		return e.report, nil
	}

	// Expand tasks and look up what is already known.
	nodes, err := e.plan()
	if err != nil {
		return nil, err
	}
	e.report.Tools = e.tools.all()
	if err := sameTools(o.ExpectTools, e.report.Tools); err != nil {
		return nil, err
	}
	for _, tool := range e.report.Tools {
		if tool[1] == "-" && !planOnly {
			e.warn(fmt.Sprintf("toolchain program %q was not found on PATH", tool[0]))
		}
	}
	e.warnAboutPath()
	if !planOnly && e.snap.Dir == "" && e.hasWork(nodes) {
		// Something has to run. Freeze the work tree: copy every file and
		// compute its id from the copy, so that what tasks read is exactly
		// what their results are recorded for, whatever happens to the work
		// tree meanwhile.
		freezeStart := time.Now()
		defer busy()()
		frozen, err := e.freeze()
		if e.runDir != "" && !o.Keep {
			defer discard(e.runDir)
		} else if o.Keep {
			e.report.Kept = e.runDir
		}
		if err != nil {
			return nil, err
		}
		if !e.snap.UseDir(frozen) {
			// The copy differs from what the index said: a file changed in
			// between. The copy is what counts, so plan again from it.
			e.snap = frozen
			if nodes, err = e.plan(); err != nil {
				return nil, err
			}
		}
		e.report.FreezeMs = time.Since(freezeStart).Milliseconds()
		e.tracker = view.TrackerWorks(e.runDir)
		if !e.tracker {
			e.warn("this filesystem does not record reads, so every task is keyed on its whole scope")
		} else if e.runner.Name() != "ns" && copiesHideReads(e.runDir) {
			// Only the sandbox's filter stops a task from copying a file
			// without reading it, so without it no read can be proven.
			e.tracker = false
			e.warn("on this filesystem a file can be copied without being seen as read, and only the Linux sandbox's " +
				"system call filter prevents that, so every task is keyed on its whole scope. `dejamo doctor` says what to change")
		}
		e.report.Tracker = map[bool]string{true: "atime", false: "none"}[e.tracker]
	}
	e.report.Source = e.snap.Source
	e.report.Files = e.snap.Len()
	e.emit(Event{Kind: "snapshot", Report: e.report})
	e.emit(Event{Kind: "planned", Report: e.report})

	if planOnly {
		for _, n := range nodes {
			if n.outcome.Status != StatusHit {
				n.outcome.Status = StatusMiss
			}
		}
		e.report.Wall = time.Since(start)
		return e.report, nil
	}

	// Decide what this invocation executes.
	toRun := 0
	for _, n := range nodes {
		if n.outcome.Status == StatusHit {
			close(n.done)
			e.emit(Event{Kind: "done", Outcome: n.outcome})
			continue
		}
		if !e.mine(n) {
			n.outcome.Status = StatusOther
			n.outcome.Why = fmt.Sprintf("left to shard %d of %d", n.outcome.Index%o.ShardN+1, o.ShardN)
			close(n.done)
			e.emit(Event{Kind: "done", Outcome: n.outcome})
			continue
		}
		toRun++
		n.run = true
	}
	if toRun == 0 {
		e.report.Wall = time.Since(start)
		return e.report, nil
	}

	// Dependencies are only needed when something runs.
	if err := e.prepareDeps(ctx); err != nil {
		for _, n := range nodes {
			if n.run {
				n.outcome.Status = StatusError
				n.outcome.Err = err
				close(n.done)
				e.emit(Event{Kind: "done", Outcome: n.outcome})
			}
		}
		e.report.Wall = time.Since(start)
		return e.report, nil
	}

	// Execute. The run cannot end before its longest task does, so tasks
	// start in the order of how long each took last time, longest first. A
	// task nobody has timed yet might be the longest, and starts before
	// those.
	order := make([]*node, 0, toRun)
	for _, n := range nodes {
		if n.run {
			order = append(order, n)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if a.timed != b.timed {
			return !a.timed
		}
		return a.expect > b.expect
	})
	slots := newSlots(o.Jobs)
	var run sync.WaitGroup
	for rank, n := range order {
		n.rank = rank
		weight := n.inst.Cpus
		if weight == 0 {
			weight = 1
		}
		if weight < 0 || weight > o.Jobs {
			weight = o.Jobs
		}
		// A task that waits for nothing takes its place in the queue here,
		// so that the order holds from the first task on. One that needs
		// another task of this run joins when that task is done.
		var turn *ticket
		waits := false
		for _, d := range n.deps {
			waits = waits || d.run
		}
		if !waits {
			turn = slots.enqueue(weight, rank)
		}
		run.Add(1)
		go func() {
			defer run.Done()
			defer close(n.done)
			for _, d := range n.deps {
				select {
				case <-d.done:
				case <-ctx.Done():
				}
				if s := d.outcome.Status; s != StatusHit && s != StatusPassed && s != StatusOther {
					if turn != nil {
						slots.leave(turn)
					}
					n.outcome.Status = StatusSkipped
					n.outcome.Why = "needs " + d.outcome.Name + ", which did not pass"
					e.emit(Event{Kind: "done", Outcome: n.outcome})
					return
				}
			}
			if turn == nil {
				turn = slots.enqueue(weight, rank)
			}
			if err := slots.wait(ctx, turn); err != nil {
				n.outcome.Status = StatusError
				n.outcome.Err = err
				e.emit(Event{Kind: "done", Outcome: n.outcome})
				return
			}
			defer slots.release(weight)
			e.emit(Event{Kind: "start", Outcome: n.outcome})
			e.execute(ctx, n, n.outcome.Index)
			e.emit(Event{Kind: "done", Outcome: n.outcome})
		}()
	}
	run.Wait()
	if err := e.store.Flush(); err != nil {
		e.warn("results were not published: " + err.Error())
	}
	e.report.Wall = time.Since(start)
	return e.report, nil
}

// plan expands the selected tasks against the snapshot and looks up, for
// each, whether a trusted result already exists.
func (e *engine) plan() ([]*node, error) {
	e.mu.Lock()
	e.scopes = map[string]*snapshot.Scoped{}
	e.always = map[string][][3]string{}
	e.mu.Unlock()
	e.identifySetup()
	// A name such as test[2/8] asks for one group of a split task.
	var plain []string
	groups := map[string][]string{} // task -> group names asked for
	whole := map[string]bool{}
	for _, name := range e.o.Tasks {
		if task, _, ok := strings.Cut(name, "["); ok && strings.HasSuffix(name, "]") {
			groups[task] = append(groups[task], name)
			plain = append(plain, task)
		} else {
			whole[name] = true
			plain = append(plain, name)
		}
	}
	names, err := e.cfg.Select(plain)
	if err != nil {
		return nil, err
	}
	insts, err := e.cfg.Instances(names, e.snap.Paths())
	if err != nil {
		return nil, err
	}
	perTask := map[string]int{}
	for _, inst := range insts {
		perTask[inst.Task]++
	}
	for _, name := range names {
		if perTask[name] == 0 {
			e.warn(fmt.Sprintf("task %q has nothing to run: its split matches no file", name))
		}
	}
	if len(groups) > 0 {
		kept := insts[:0]
		seen := map[string]bool{}
		for _, inst := range insts {
			asked, narrowed := groups[inst.Task]
			if narrowed && !whole[inst.Task] && !contains(asked, inst.Name) {
				continue
			}
			seen[inst.Name] = true
			kept = append(kept, inst)
		}
		insts = kept
		for task, asked := range groups {
			for _, name := range asked {
				if !seen[name] {
					return nil, fmt.Errorf("task %q has no group %q; `dejamo plan %s` lists its groups", task, name, task)
				}
			}
		}
	}
	lookupStart := time.Now()
	nodes := make([]*node, len(insts))
	byTask := map[string][]*node{}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, inst := range insts {
		n := &node{inst: inst, done: make(chan struct{})}
		n.sc = e.scopeFor(inst)
		n.key = e.keyFor(inst)
		n.outcome = &Outcome{Name: inst.Name, Task: inst.Task, Run: inst.Run, Cwd: inst.Cwd, Index: i, Key: n.key.Key(), Scope: len(n.sc.Paths())}
		nodes[i] = n
		byTask[inst.Task] = append(byTask[inst.Task], n)
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			e.lookup(n)
		}()
	}
	wg.Wait()
	e.report.LookupMs += time.Since(lookupStart).Milliseconds()
	e.report.Outcomes = make([]*Outcome, 0, len(nodes))
	for _, n := range nodes {
		for _, dep := range n.inst.Needs {
			n.deps = append(n.deps, byTask[dep]...)
		}
		e.report.Outcomes = append(e.report.Outcomes, n.outcome)
	}
	return nodes, nil
}

// mine reports whether this invocation is the one to run n. A task belongs
// to a shard by its position among all tasks, never by what happens to be
// missing: shards start at different moments and each sees the others'
// results arrive.
func (e *engine) mine(n *node) bool {
	return e.o.ShardN <= 0 || n.outcome.Index%e.o.ShardN == e.o.Shard-1
}

// hasWork reports whether this invocation has anything to run.
func (e *engine) hasWork(nodes []*node) bool {
	for _, n := range nodes {
		if n.outcome.Status != StatusHit && e.mine(n) {
			return true
		}
	}
	return false
}

// copiesHideReads is view.CopiesHideReads; tests replace it.
var copiesHideReads = view.CopiesHideReads

// beforeFreeze, when set, runs between planning from git's index and copying
// the work tree. Tests use it to change files in that gap.
var beforeFreeze func()

// freeze copies the work tree into a new run directory and returns the
// snapshot computed from the copy.
func (e *engine) freeze() (*snapshot.Snapshot, error) {
	if beforeFreeze != nil {
		beforeFreeze()
	}
	sum := sha256.Sum256([]byte(e.o.Root))
	runs := filepath.Join(Home(), "runs", hex.EncodeToString(sum[:6]))
	sweep(runs)
	if err := os.MkdirAll(runs, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(runs, "r-")
	if err != nil {
		return nil, err
	}
	e.runDir = dir
	return snapshot.FromWorktree(e.o.Root, filepath.Join(dir, "base"), e.skip)
}

func (e *engine) emit(ev Event) {
	if e.o.Progress != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.o.Progress(ev)
	}
}

func (e *engine) warn(msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, w := range e.report.Warnings {
		if w == msg {
			return
		}
	}
	e.report.Warnings = append(e.report.Warnings, msg)
}

// loadConfig reads the configuration of the content being checked and the
// trust policy. The policy says whose results count, so a change must not be
// able to choose it for itself:
//
//   - With PolicyRev it comes from that commit, and so does the list of
//     environment variables tasks may receive.
//   - A shared stage has no other source: without PolicyRev it refuses to
//     work.
//   - Stage local takes it from the default branch of the remote the
//     repository was cloned from when that has a configuration, and from the
//     work tree otherwise. See settlePolicy.
func (e *engine) loadConfig() error {
	data, err := e.readConfig(e.o.TreeRev)
	if err != nil {
		return err
	}
	if e.cfg, err = config.Parse(data); err != nil {
		return err
	}
	e.policy = e.cfg.Trust
	switch {
	case e.o.PolicyRev != "":
		// Resolve the name first: git reports a commit it does not have and
		// a file the commit does not have in the same words, and only the
		// second may mean "no policy".
		commit := gitx.ResolveCommit(e.o.Root, e.o.PolicyRev)
		if commit == "" {
			return fmt.Errorf("--policy-rev %s does not name a commit in this repository (a shallow clone may not have it)", e.o.PolicyRev)
		}
		e.report.Policy = commit
		e.policy = nil
		e.allowedEnv = map[string]bool{}
		data, err := gitx.ReadBlobAt(e.o.Root, commit, config.FileName)
		switch {
		case errors.Is(err, gitx.ErrNoPath):
			// The trusted revision has no configuration: defaults apply.
		case err != nil:
			return fmt.Errorf("reading the trust policy at %s: %w", e.o.PolicyRev, err)
		default:
			trusted, err := config.Parse(data)
			if err != nil {
				return fmt.Errorf("trust policy at %s: %w", e.o.PolicyRev, err)
			}
			e.policy = trusted.Trust
			for _, name := range trusted.EnvNames() {
				e.allowedEnv[name] = true
			}
		}
	case e.o.Stage != "local":
		return fmt.Errorf("stage %s needs --policy-rev: the commit whose %s says whose results count. Without it the change being checked would decide that for itself. Name a commit the change cannot alter, such as the default branch as fetched (origin/main)", e.o.Stage, config.FileName)
	default:
		// Read while the snapshot is taken; settlePolicy picks it up.
		e.policyDefault = make(chan defaultTrust, 1)
		go func() { e.policyDefault <- defaultPolicy(e.o.Root) }()
	}
	if e.policy == nil {
		e.policy = &trust.Policy{}
	}
	return nil
}

// defaultPolicyRef names the default branch of the remote a repository was
// cloned from, as of the last fetch.
const defaultPolicyRef = "refs/remotes/origin/HEAD"

// defaultTrust is what the default branch says about whose results count.
type defaultTrust struct {
	policy *trust.Policy // nil when the branch, or a configuration on it, does not exist
	broken string        // why the configuration that is there cannot be used
}

// defaultPolicy returns the trust policy at defaultPolicyRef.
//
// A configuration that is there and cannot be read gives the empty policy,
// under which only this machine's own results count, not the policy of the
// work tree: falling back to the work tree would hand the decision to
// whichever branch is checked out exactly when something is wrong.
func defaultPolicy(root string) defaultTrust {
	// The branch first: git words a branch it does not have and a file the
	// branch does not have alike, and only the second is a state of the
	// project.
	commit := gitx.ResolveCommit(root, defaultPolicyRef)
	if commit == "" {
		return defaultTrust{}
	}
	data, err := gitx.ReadBlobAt(root, commit, config.FileName)
	if errors.Is(err, gitx.ErrNoPath) {
		return defaultTrust{}
	}
	if err == nil {
		var cfg *config.File
		if cfg, err = config.Parse(data); err == nil {
			if cfg.Trust == nil {
				return defaultTrust{policy: &trust.Policy{}}
			}
			return defaultTrust{policy: cfg.Trust}
		}
	}
	return defaultTrust{policy: &trust.Policy{}, broken: err.Error()}
}

// settlePolicy finishes what loadConfig started and tells the stores which
// records are too old to keep.
//
// At stage local a checked-out branch could otherwise declare its own
// author's key trusted and bring results for itself along. So the policy of
// the default branch wins where there is one. A developer who is changing
// the policy sees a note saying so, and --policy-rev picks another commit.
func (e *engine) settlePolicy() {
	if e.policyDefault != nil {
		if d := <-e.policyDefault; d.policy != nil {
			switch {
			case d.broken != "":
				e.warn(fmt.Sprintf("whose results count is decided by the default branch of origin here, and its %s cannot be used (%s). Until that is repaired only results made on this machine count; --policy-rev names another commit to take the policy from", config.FileName, d.broken))
			case !samePolicy(d.policy, e.policy):
				e.warn("whose results count is decided by the default branch of origin here, and the trust section of this work tree differs from it; pass --policy-rev HEAD to try a policy you have committed")
			}
			e.policy = d.policy
			e.report.Policy = "origin/HEAD"
		}
		e.policyDefault = nil
	}
	// A record that the policy would no longer accept for its age is not
	// worth listing or keeping. One day of slack covers clocks that disagree.
	days := 30
	if g := e.policy.GitHub; g != nil && g.MaxAgeDays > 0 {
		days = g.MaxAgeDays
	}
	keep := time.Duration(days+1) * 24 * time.Hour
	now := time.Now()
	e.stores.SetExpiry(func(name string) bool { return record.Expired(name, now, keep) })
}

func samePolicy(a, b *trust.Policy) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func (e *engine) readConfig(rev string) ([]byte, error) {
	if rev != "" {
		data, err := gitx.ReadBlobAt(e.o.Root, rev, config.FileName)
		if errors.Is(err, gitx.ErrNoPath) {
			return nil, config.ErrNoConfig
		}
		return data, err
	}
	data, err := os.ReadFile(filepath.Join(e.o.Root, config.FileName))
	if os.IsNotExist(err) {
		return nil, config.ErrNoConfig
	}
	return data, err
}

// Variables that carry the credentials dejamo itself works with. A task that
// received one could sign results or write to the store, so the
// configuration can never name them.
var (
	secretEnvPrefixes = []string{"ACTIONS_", "DEJAMO_"}
	secretEnvNames    = map[string]bool{"GITHUB_TOKEN": true, "GH_TOKEN": true, "GH_ENTERPRISE_TOKEN": true, "GITHUB_ENTERPRISE_TOKEN": true}
)

// checkEnvNames refuses environment variables that would hand a task dejamo's
// own credentials and, when the trust policy comes from another revision,
// variables that revision does not already declare: otherwise a change could
// ask for any secret of the job it runs in.
func (e *engine) checkEnvNames() error {
	for _, name := range e.cfg.EnvNames() {
		if secretEnvNames[name] {
			return fmt.Errorf("%s: the environment variable %s can never be passed to tasks", config.FileName, name)
		}
		for _, p := range secretEnvPrefixes {
			if strings.HasPrefix(name, p) {
				return fmt.Errorf("%s: the environment variable %s can never be passed to tasks", config.FileName, name)
			}
		}
		if e.allowedEnv != nil && !e.allowedEnv[name] {
			return fmt.Errorf("%s: the environment variable %s is not declared at %s; tasks can receive it once that declaration is there", config.FileName, name, e.o.PolicyRev)
		}
	}
	return nil
}

func (e *engine) openStores() error {
	specs := e.o.Stores
	if len(specs) == 0 {
		specs = e.cfg.Store
	}
	e.local = store.NewDir(filepath.Join(e.stateDir, "store"))
	e.stores = &store.Multi{Stores: []store.Store{e.local}}
	e.store = e.stores
	for _, spec := range specs {
		s, err := store.Open(spec, e.o.Root)
		if err != nil {
			e.closeStores()
			return err
		}
		e.stores.Stores = append(e.stores.Stores, s)
	}
	return nil
}

// closeStores stops the helper processes stores keep for reading.
func (e *engine) closeStores() {
	if e.stores != nil {
		e.stores.Close()
	}
}

// identifySetup computes the part of every key that stands for installed
// dependencies: the setup command and the files it works from.
func (e *engine) identifySetup() {
	if e.cfg.Setup == nil {
		return
	}
	e.setupKey = &record.SetupKey{Run: e.cfg.Setup.Run, Files: e.alwaysFor(e.cfg.SetupFiles())}
}

func (e *engine) scopeFor(inst config.Instance) *snapshot.Scoped {
	id := strings.Join(inst.Scope, "\x00")
	e.mu.Lock()
	defer e.mu.Unlock()
	if sc, ok := e.scopes[id]; ok {
		return sc
	}
	sc := e.snap.Scope(inst.ScopeSet)
	e.scopes[id] = sc
	return sc
}

// alwaysFor returns path, mode and id of the snapshot files that match the
// patterns.
func (e *engine) alwaysFor(patterns []string) [][3]string {
	id := strings.Join(patterns, "\x00")
	e.mu.Lock()
	defer e.mu.Unlock()
	if a, ok := e.always[id]; ok {
		return a
	}
	set := glob.MustCompile(patterns)
	out := [][3]string{}
	for _, p := range e.snap.Paths() {
		if set.Match(p) {
			en, _ := e.snap.Get(p)
			out = append(out, [3]string{p, en.ModeString(), en.ID})
		}
	}
	e.always[id] = out
	return out
}

func (e *engine) keyFor(inst config.Instance) record.KeyInput {
	k := record.KeyInput{
		V:         record.SchemaVersion,
		Task:      inst.Task,
		Run:       inst.Run,
		Cwd:       inst.Cwd,
		Files:     inst.Files,
		Scope:     inst.Scope,
		Mounts:    append([]string(nil), e.cfg.Mounts...),
		Existence: e.cfg.Existence,
		Home:      e.cfg.Home,
		Network:   inst.Network,
		Env:       [][2]string{},
		Always:    e.alwaysFor(inst.Always),
		Toolchain: e.toolsFor(inst),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
		Setup:     e.setupKey,
		Inputs:    inst.Inputs,
	}
	sort.Strings(k.Mounts)
	if inst.Portable {
		k.Platform = "any"
	}
	for _, name := range inst.Env {
		v, ok := os.LookupEnv(name)
		h := "-"
		if ok {
			sum := sha256.Sum256([]byte(v))
			h = hex.EncodeToString(sum[:])
		}
		k.Env = append(k.Env, [2]string{name, h})
	}
	return k
}

// execute runs one instance in a fresh view and records the result.
func (e *engine) execute(ctx context.Context, n *node, idx int) {
	o := n.outcome
	fail := func(err error) {
		o.Status = StatusError
		o.Err = err
	}
	taskDir := filepath.Join(e.runDir, "t", strconv.Itoa(idx))
	viewDir := filepath.Join(taskDir, "v", filepath.Base(e.o.Root))
	home := filepath.Join(taskDir, "home")
	tmp := filepath.Join(taskDir, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fail(err)
			return
		}
	}
	v, copied, err := e.makeView(n.sc, viewDir, n.rank)
	if !e.o.Keep && !copied {
		// A view built file by file holds real copies, so it goes as soon as
		// the task is done. A view copied in one call shares its storage
		// and is left for the end of the run, where removing it does not
		// hold up a job slot.
		defer os.RemoveAll(taskDir)
	}
	if err != nil {
		fail(err)
		return
	}
	if n.inst.Cwd != "" {
		if fi, err := os.Stat(filepath.Join(viewDir, filepath.FromSlash(n.inst.Cwd))); err != nil || !fi.IsDir() {
			fail(fmt.Errorf("working directory %q is not in the task's scope", n.inst.Cwd))
			return
		}
	}

	logFile, logPath, err := e.openLog(n.inst.Name)
	if err != nil {
		fail(err)
		return
	}
	defer logFile.Close()
	o.LogPath = logPath

	spec := sandbox.Spec{
		Name:      n.inst.Name,
		ViewRoot:  viewDir,
		RepoRoot:  e.o.Root,
		Cwd:       n.inst.Cwd,
		Shell:     n.inst.Run,
		Env:       e.env(n.inst.Name, home, tmp, n.inst.Env, e.binDirs(viewDir, n.inst.Cwd)),
		Tmp:       tmp,
		Mounts:    e.mountsFor(n.sc),
		MountRoot: e.mountRoot,
		ReadOnly:  e.exposed,
		Network:   n.inst.Network,
		Stdout:    logFile,
		Stderr:    logFile,
		Timeout:   n.inst.Timeout,
	}
	if e.cfg.Home == "empty" {
		spec.Home = home
	}
	res, err := e.runner.Run(ctx, spec)
	if err != nil {
		fail(err)
		return
	}
	o.Duration = res.Duration
	o.Exit = res.Exit
	if res.TimedOut {
		fmt.Fprintf(logFile, "\ndejamo: stopped after %s\n", n.inst.Timeout)
	}
	if res.Exit != 0 {
		o.Status = StatusFailed
		return
	}

	var usage view.Usage
	tracker := "none"
	switch {
	case n.inst.Inputs == "scope":
		usage, tracker = v.Everything(), "scope"
	case e.tracker:
		if usage, err = v.Probe(); err != nil {
			fail(err)
			return
		}
		tracker = "atime"
	default:
		usage = v.Everything()
	}
	rec := &record.Record{
		V:        record.SchemaVersion,
		Task:     n.inst.Name,
		L1:       o.Key,
		Manifest: e.manifest(usage, n.sc, tracker, n.inst.Cwd),
		Result:   record.Result{Exit: 0, DurationMs: res.Duration.Milliseconds()},
		Executor: record.Executor{Isolation: e.runner.Name(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Version: e.o.Version, Deps: e.deps},
		Origin:   e.origin(),
	}
	sig, err := e.signer.Sign(rec.BodyDigest())
	if err != nil {
		// The run itself passed; only its reuse is lost.
		e.warn(fmt.Sprintf("%s: result not signed (%v), so it will run again next time", n.inst.Name, err))
	} else {
		rec.Sig = sig
		target := e.store
		if !e.share {
			target = e.local
		}
		if err := target.Put(o.Key, rec.Name(), rec.Encode()); err != nil {
			e.warn(fmt.Sprintf("%s: result not stored: %v", n.inst.Name, err))
		}
	}
	o.Status = StatusPassed
	o.Record = rec
	o.Read = len(rec.Manifest.Files)
}

// makeView gives a task its private view of the scope sc in dir, with the
// dependency directories in place where the runner needs them mirrored. It
// reports whether the view is a one-call copy of the scope's prototype.
//
// Creating a file costs about as much whatever is in it, and a view has one
// per file of the scope. Where the file system can copy a whole directory
// tree in one call (APFS), the scope is laid out once per run and each task
// gets a copy of that, at a small fraction of the cost.
//
// The file system makes such copies one at a time, however many are asked
// for at once. Tasks therefore take turns, in the order they start in, so
// that the task the run waits for longest is not the one left waiting for
// its copy.
func (e *engine) makeView(sc *snapshot.Scoped, dir string, rank int) (*view.View, bool, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, false, err
	}
	if fsx.TreeClones && !e.noTreeClone.Load() {
		p, err := e.prototypeOf(sc)
		if err == nil {
			var v *view.View
			v, err = p.Clone(dir, func() func() {
				turn := e.copying.enqueue(1, rank)
				e.copying.wait(context.Background(), turn)
				return func() { e.copying.release(1) }
			})
			if err == nil {
				return v, true, nil
			}
		}
		if !e.noTreeClone.Swap(true) && !errors.Is(err, fsx.ErrNoTreeClone) {
			e.warn("views are built file by file, which is slower: " + err.Error())
		}
	}
	v, err := view.Materialize(sc, dir)
	if err != nil {
		return nil, false, err
	}
	placed, err := e.placeMounts(sc, dir)
	if err != nil {
		return nil, false, err
	}
	if placed {
		// Putting a dependency directory into the view changed the directory
		// that holds it, which would look like the task listing it.
		err = v.Seal()
	}
	return v, false, err
}

func (e *engine) prototypeOf(sc *snapshot.Scoped) (*view.View, error) {
	e.mu.Lock()
	p := e.protos[sc]
	if p == nil {
		p = &prototype{dir: filepath.Join(e.runDir, "p", strconv.Itoa(len(e.protos)), filepath.Base(e.o.Root))}
		e.protos[sc] = p
	}
	e.mu.Unlock()
	p.once.Do(func() {
		if p.err = os.MkdirAll(filepath.Dir(p.dir), 0o755); p.err != nil {
			return
		}
		if p.v, p.err = view.Prototype(sc, p.dir); p.err != nil {
			return
		}
		// Copies of the prototype are sealed when they are made.
		_, p.err = e.placeMounts(sc, p.dir)
	})
	return p.v, p.err
}

// mountsFor returns the dependency directories a task of scope sc can
// reach: those whose parent directory holds files of the scope. A scope
// that leaves a part of the repository out leaves out what is installed
// there too.
func (e *engine) mountsFor(sc *snapshot.Scoped) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m, ok := e.scopeMounts[sc]; ok {
		return m
	}
	dirs := map[string]bool{"": true}
	for _, d := range sc.Dirs() {
		dirs[d] = true
	}
	out := []string{}
	for _, m := range e.mountDirs {
		if dirs[parentDir(m)] {
			out = append(out, m)
		}
	}
	e.scopeMounts[sc] = out
	return out
}

// placeMounts prepares the view at dir for the dependency directories of its
// scope and reports whether it changed the view. A runner that mounts them
// gets its mount points; for the others the directories are linked in.
func (e *engine) placeMounts(sc *snapshot.Scoped, dir string) (bool, error) {
	placed := false
	for _, m := range e.mountsFor(sc) {
		if e.runner.MirrorsMounts() {
			if err := view.MirrorMount(e.mountRoot, dir, m, e.mountNames); err != nil {
				return placed, fmt.Errorf("linking %s: %w", m, err)
			}
			placed = true
			continue
		}
		if fi, err := os.Lstat(filepath.Join(e.mountRoot, filepath.FromSlash(m))); err != nil || !fi.IsDir() {
			continue // nothing installed there, so nothing gets mounted
		}
		// mountsFor only names directories directly inside a directory of
		// the scope, and the snapshot holds nothing under a mount name, so
		// this creates one directory in a directory dejamo made itself.
		if err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(m)), 0o755); err != nil && !os.IsExist(err) {
			return placed, fmt.Errorf("mount point %s: %w", m, err)
		}
		placed = true
	}
	return placed, nil
}

// openLog creates the log file of one command. Each run has its own log
// directory, so two runs at once do not write over each other.
func (e *engine) openLog(name string) (*os.File, string, error) {
	e.mu.Lock()
	if e.logDir == "" {
		logs := filepath.Join(e.stateDir, "logs")
		sweepOld(logs, 20)
		e.logDir = filepath.Join(logs, time.Now().UTC().Format("20060102-150405")+"-"+filepath.Base(e.runDir))
	}
	dir := e.logDir
	e.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	p := filepath.Join(dir, safeName(name)+".log")
	f, err := os.Create(p)
	return f, p, err
}

// sweepOld keeps the newest keep entries of dir.
func sweepOld(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		names = append(names, en.Name())
	}
	sort.Strings(names) // names start with a timestamp
	for _, n := range names[:len(names)-keep] {
		os.RemoveAll(filepath.Join(dir, n))
	}
}

// manifest turns what the task touched into what its result depends on.
func (e *engine) manifest(u view.Usage, sc *snapshot.Scoped, tracker, cwd string) record.Manifest {
	m := record.Manifest{Tracker: tracker}
	read := map[string]struct{}{}
	for _, p := range u.Read {
		read[p] = struct{}{}
	}
	if e.runner.MirrorsMounts() && len(e.escapes) > 0 {
		// An installed dependency links back into these directories. A read
		// through such a link reaches the work tree itself and is not seen,
		// so their files count as read.
		for _, p := range sc.Paths() {
			for _, d := range e.escapes {
				if d == "" || p == d || strings.HasPrefix(p, d+"/") {
					read[p] = struct{}{}
					break
				}
			}
		}
	}
	// dejamo sees a file being read and a directory being listed. It does not
	// see a task asking for a name that is not there. In the default mode it
	// therefore assumes that a task asks for missing names where tools
	// usually do: next to and above the files it read (a shadowing module, a
	// configuration file found by walking up), in and above its working
	// directory, and above the directories it listed. All of those count by
	// their list of entries.
	dirs := map[string]struct{}{}
	upFrom := func(d string) {
		for ; ; d = parentDir(d) {
			if _, seen := dirs[d]; seen {
				return
			}
			dirs[d] = struct{}{}
			if d == "" {
				return
			}
		}
	}
	ancestors := e.cfg.Existence == "ancestors"
	if ancestors {
		upFrom(cwd)
	}
	for _, d := range u.Listed {
		if ancestors {
			upFrom(d)
		} else {
			dirs[d] = struct{}{}
		}
	}
	if e.cfg.Existence == "scope" {
		for _, d := range sc.Dirs() {
			dirs[d] = struct{}{}
		}
	}
	for p := range read {
		en, ok := sc.Snap.Get(p)
		if !ok || !sc.Has(p) {
			continue
		}
		m.Files = append(m.Files, [3]string{p, en.ModeString(), en.ID})
		if ancestors {
			upFrom(parentDir(p))
		}
	}
	for d := range dirs {
		h, ok := sc.ListingHash(d)
		if !ok {
			continue
		}
		name := d
		if name == "" {
			name = "."
		}
		m.Dirs = append(m.Dirs, [2]string{name, h})
	}
	m.Normalize()
	return m
}

func parentDir(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

func (e *engine) origin() record.Origin {
	or := record.Origin{Stage: e.o.Stage, Time: time.Now().UTC().Format(time.RFC3339)}
	if sha := os.Getenv("GITHUB_SHA"); sha != "" {
		or.Commit = sha
	} else {
		or.Commit = gitx.ResolveCommit(e.o.Root, "HEAD")
	}
	if id := os.Getenv("GITHUB_RUN_ID"); id != "" {
		or.Run = strings.TrimSuffix(os.Getenv("GITHUB_SERVER_URL"), "/") + "/" + os.Getenv("GITHUB_REPOSITORY") + "/actions/runs/" + id
		or.Actor = os.Getenv("GITHUB_ACTOR")
	}
	return or
}

// warnAboutPath speaks up about directories of PATH inside the repository,
// which tasks do not get (see programDirs), where that changes something.
func (e *engine) warnAboutPath() {
	shadows := e.tools.shadows()
	names := make([]string, 0, len(shadows))
	for name := range shadows {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		hint := "./" + name
		if rel, err := filepath.Rel(e.o.Root, shadows[name]); err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
			hint = "./" + filepath.ToSlash(filepath.Join(rel, name))
		}
		e.warn(fmt.Sprintf("a command runs %q, which PATH has only in %s, inside the repository. Tasks see the repository through their private copy and do not search that directory: write the path in the command instead, such as %s from the repository root", name, shadows[name], hint))
	}
	if e.o.Stage != "local" && len(e.tools.hidden) > 0 {
		// Tasks are kept away from it, but dejamo's own helpers are not.
		e.warn(fmt.Sprintf("PATH contains %s, inside the repository. At stage %s the files there come from the change being checked, and programs that dejamo itself starts, such as git, are found through PATH: take the directory out of PATH for this job", strings.Join(e.tools.hidden, ", "), e.o.Stage))
	}
}

// env builds the complete environment of a command. Nothing of the host
// environment reaches it unless it is listed here or in the configuration,
// so an undeclared variable cannot change a result. PATH is the host's
// without the directories that lie inside the repository.
func (e *engine) env(name, home, tmp string, declared, binDirs []string) []string {
	path := e.tools.taskPath
	if len(binDirs) > 0 {
		path = strings.Join(binDirs, string(os.PathListSeparator)) + string(os.PathListSeparator) + path
	}
	env := []string{
		"PATH=" + path,
		"TMPDIR=" + tmp,
		"LANG=en_US.UTF-8",
		"TZ=UTC",
		"CI=true",
		"DEJAMO=1",
		"DEJAMO_TASK=" + name,
	}
	hostHome, _ := os.UserHomeDir()
	if e.cfg.Home == "empty" {
		env = append(env, "HOME="+home)
	} else {
		env = append(env, "HOME="+hostHome)
	}
	seen := map[string]bool{"PATH": true, "TMPDIR": true, "LANG": true, "TZ": true, "CI": true, "HOME": true, "DEJAMO": true, "DEJAMO_TASK": true}
	add := func(name string) {
		if seen[name] {
			return
		}
		if v, ok := os.LookupEnv(name); ok {
			seen[name] = true
			env = append(env, name+"="+v)
		}
	}
	for _, name := range config.DefaultPassEnv {
		add(name)
	}
	for _, name := range e.cfg.PassEnv {
		add(name)
	}
	for _, name := range e.cfg.Env {
		add(name)
	}
	for _, name := range declared {
		add(name)
	}
	if !seen["COREPACK_HOME"] && e.cfg.Home == "empty" {
		// Corepack keeps downloaded package managers under the real home;
		// without this an empty home makes it download them again.
		if d := corepackCache(hostHome); d != "" {
			env = append(env, "COREPACK_HOME="+d)
		}
	}
	return env
}

// binDirs returns the directories of installed dependencies' programs that
// go in front of a task's PATH, nearest first: node_modules/.bin of the
// working directory and of each directory above it, where one is installed.
// A task can then say "vitest run" without going through a package manager.
func (e *engine) binDirs(viewDir, cwd string) []string {
	if !e.mountNames["node_modules"] {
		return nil
	}
	have := map[string]bool{}
	for _, m := range e.mountDirs {
		have[m] = true
	}
	base := viewDir
	if !e.runner.MirrorsMounts() {
		base = e.o.Root // an isolated task sees the view at the repository's own path
	}
	var out []string
	for d := cwd; ; d = parentDir(d) {
		rel := "node_modules"
		if d != "" {
			rel = d + "/node_modules"
		}
		if have[rel] {
			out = append(out, filepath.Join(base, filepath.FromSlash(rel), ".bin"))
		}
		if d == "" {
			break
		}
	}
	return out
}

func corepackCache(hostHome string) string {
	if hostHome == "" {
		return ""
	}
	for _, d := range []string{filepath.Join(hostHome, "Library", "Caches", "node", "corepack"), filepath.Join(hostHome, ".cache", "node", "corepack")} {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			return d
		}
	}
	return ""
}

// slots hands out a fixed number of places to tickets, most urgent first.
// The ticket at the head of the queue is served before any behind it, also
// when one behind it would fit and it does not: a task that needs many
// places is then never passed over for ever.
type slots struct {
	mu    sync.Mutex
	free  int
	queue []*ticket // waiting, lowest rank first
}

// ticket is one request for places.
type ticket struct {
	n     int
	rank  int
	ready chan struct{} // closed once the places are taken
}

func newSlots(n int) *slots {
	return &slots{free: n}
}

// enqueue asks for n places. Tickets are served by rank, lowest first, and
// in the order they came where ranks are equal.
func (s *slots) enqueue(n, rank int) *ticket {
	t := &ticket{n: n, rank: rank, ready: make(chan struct{})}
	s.mu.Lock()
	i := sort.Search(len(s.queue), func(i int) bool { return s.queue[i].rank > rank })
	s.queue = append(s.queue, nil)
	copy(s.queue[i+1:], s.queue[i:])
	s.queue[i] = t
	s.serve()
	s.mu.Unlock()
	return t
}

// serve gives places to the tickets at the head of the queue for as long
// as they fit. The caller holds s.mu.
func (s *slots) serve() {
	for len(s.queue) > 0 && s.queue[0].n <= s.free {
		t := s.queue[0]
		s.queue = s.queue[1:]
		s.free -= t.n
		close(t.ready)
	}
}

// wait returns once t has its places, which the caller then releases, or
// with the context's error once the context is done, and then t holds
// nothing.
func (s *slots) wait(ctx context.Context, t *ticket) error {
	select {
	case <-t.ready:
		if ctx.Err() == nil {
			return nil
		}
	case <-ctx.Done():
	}
	s.leave(t)
	return ctx.Err()
}

// leave withdraws t: from the queue if it still waits, and otherwise it
// gives back the places t was given.
func (s *slots) leave(t *ticket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-t.ready:
		s.free += t.n
	default:
		for i, q := range s.queue {
			if q == t {
				s.queue = append(s.queue[:i], s.queue[i+1:]...)
				break
			}
		}
	}
	s.serve()
}

func (s *slots) release(n int) {
	s.mu.Lock()
	s.free += n
	s.serve()
	s.mu.Unlock()
}

// sweep removes run directories that an interrupted run left behind.
func sweep(runs string) {
	entries, err := os.ReadDir(runs)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-12 * time.Hour)
	for _, en := range entries {
		info, err := en.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if dir := filepath.Join(runs, en.Name()); strings.HasSuffix(dir, ".gone") {
			removeLater(dir) // a removal that was cut short
		} else {
			discard(dir)
		}
	}
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
