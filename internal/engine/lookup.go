package engine

import (
	"fmt"
	"sort"
	"time"

	"github.com/maskjelly/dejamo/internal/record"
	"github.com/maskjelly/dejamo/internal/trust"
)

// How much of a key's history a lookup goes through.
//
// A key collects results for as long as the stores keep them, and most are
// about files that have changed since. Their names say enough to leave them
// unread. A name carries the shape of the result's manifest: which files the
// run read and which directories it depended on, without their content. A
// task tends to read the same files run after run, so there are few shapes.
// For each, dejamo reads the newest result to learn the shape, works out what
// a result of that shape must say about the files as they are now, and from
// that the name such a result has. Only results with that name are read.
//
// The limits bound the work when a task's history is unusually varied. What
// they cut off can only cause a task to run again.
const (
	maxShapes     = 64 // shapes tried, those with the newest results first
	maxCandidates = 4  // results read per shape whose name says they apply
	maxExplained  = 8  // further results read, newest first, to explain why a task runs
)

// shapeGroup is the stored results of one key that share a shape, newest
// first.
type shapeGroup struct {
	names []record.Name
}

// sortNames sorts stored names into groups by shape, the group with the
// newest result first, and also returns every name, newest first. Names that
// are not record names are dropped.
func sortNames(listed []string) ([]shapeGroup, []record.Name) {
	names := make([]record.Name, 0, len(listed))
	for _, s := range listed {
		if n, ok := record.ParseName(s); ok {
			names = append(names, n)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if !names[i].When.Equal(names[j].When) {
			return names[i].When.After(names[j].When)
		}
		return names[i].Name < names[j].Name
	})
	var groups []shapeGroup
	at := map[string]int{}
	for _, n := range names {
		i, ok := at[n.Shape]
		if !ok {
			i = len(groups)
			at[n.Shape] = i
			groups = append(groups, shapeGroup{})
		}
		groups[i].names = append(groups[i].names, n)
	}
	return groups, names
}

// load reads the record stored under name for key. It returns nil for
// anything that is not stored where its own content says it belongs: such an
// entry is damaged or was planted, and is never used.
func (e *engine) load(key string, name record.Name) *record.Record {
	data, err := e.store.Get(key, name.Name)
	if err != nil {
		return nil
	}
	rec, err := record.Decode(data)
	if err != nil || rec.L1 != key || rec.Name() != name.Name {
		return nil
	}
	return rec
}

// trusted verifies a record and says, when it does not count at this stage,
// why not.
func (e *engine) trusted(rec *record.Record) (trust.Verdict, string) {
	verdict, err := e.verifier.Verify(rec)
	if err != nil {
		return verdict, err.Error()
	}
	if !e.policy.Accepts(e.o.Stage, verdict.Tier) {
		return verdict, fmt.Sprintf("stage %s does not accept results from tier %s", e.o.Stage, verdict.Tier)
	}
	return verdict, ""
}

// lookup searches the stores for a trusted, passing result whose manifest
// still matches, and fills in the node's outcome.
func (e *engine) lookup(n *node) {
	o := n.outcome
	key := o.Key
	listed, err := e.store.List(key)
	if err != nil {
		e.warn("store: " + err.Error())
	}
	groups, names := sortNames(listed)
	if e.o.Force {
		n.expect, n.timed = lastDuration(names, func(name record.Name) *record.Record { return e.load(key, name) })
		o.Why = "forced"
		return
	}
	if len(groups) == 0 {
		o.Why = "no result yet for this command, environment and dependencies"
		return
	}
	if len(groups) > maxShapes {
		groups = groups[:maxShapes]
	}
	// A result that passed a check; anything else under this key is ignored.
	// Each is read once.
	read := map[string]*record.Record{}
	check := func(name record.Name) *record.Record {
		rec, done := read[name.Name]
		if !done {
			if rec = e.load(key, name); rec != nil && (rec.Result.Exit != 0 || rec.Pack != nil) {
				rec = nil
			}
			read[name.Name] = rec
		}
		return rec
	}
	// If the task runs, the newest result says how long that may take.
	// These are read below in any case, to explain why it runs.
	defer func() {
		if o.Status != StatusHit {
			n.expect, n.timed = lastDuration(names, check)
		}
	}()
	refused := "" // why a result for exactly these files does not count here
	for _, g := range groups {
		// The newest readable result of the group says what its shape is.
		var sample *record.Record
		for i := 0; i < len(g.names) && i < 2 && sample == nil; i++ {
			sample = check(g.names[i])
		}
		if sample == nil {
			continue
		}
		want, fits := sample.Manifest.Shape().Fill(n.sc)
		if fits {
			claim := record.ClaimOf(key, want, nil)
			tried := 0
			for _, name := range g.names {
				if name.Claim != claim {
					continue
				}
				if tried++; tried > maxCandidates {
					break
				}
				rec := check(name)
				if rec == nil || rec.Manifest.Check(n.sc) != nil {
					continue
				}
				verdict, why := e.trusted(rec)
				if why != "" {
					if refused == "" {
						refused = why // of the newest such result
					}
					continue
				}
				o.Status = StatusHit
				o.Record = rec
				o.Signer = verdict.Signer
				o.Tier = verdict.Tier
				o.Saved = time.Duration(rec.Result.DurationMs) * time.Millisecond
				o.Read = len(rec.Manifest.Files)
				return
			}
		}
	}
	// The task will run. Say why: of the results that no longer apply, the
	// one that differs least from the current files shows best what changed.
	// The results read so far are compared, and the newest few besides. A
	// result nobody trusts here explains nothing, so each is verified first.
	for i := 0; i < len(names) && i < maxExplained; i++ {
		check(names[i])
	}
	type near struct {
		rec   *record.Record
		first *record.Mismatch
		diffs int
	}
	var nears []near
	for _, rec := range read {
		if rec == nil {
			continue
		}
		if first, diffs := rec.Manifest.Diff(n.sc); first != nil {
			nears = append(nears, near{rec, first, diffs})
		}
	}
	sort.Slice(nears, func(i, j int) bool {
		a, b := nears[i], nears[j]
		switch {
		case a.diffs != b.diffs:
			return a.diffs < b.diffs
		case a.rec.Origin.Time != b.rec.Origin.Time:
			return a.rec.Origin.Time > b.rec.Origin.Time
		}
		return a.first.String() < b.first.String()
	})
	for _, nr := range nears {
		if _, why := e.trusted(nr.rec); why != "" {
			if refused == "" {
				refused = why
			}
			continue
		}
		o.Why = nr.first.String()
		if nr.diffs > 1 {
			o.Why += fmt.Sprintf(" (and %d more)", nr.diffs-1)
		}
		return
	}
	if refused != "" {
		o.Why = "stored results are not trusted here: " + refused
	} else {
		o.Why = "no usable result"
	}
}

// lastDuration returns how long the task ran for the newest stored result
// that load can read, and whether there is one among the newest few. The
// figure only decides the order tasks start in, so it is taken from a
// result as it is stored, trusted here or not.
func lastDuration(names []record.Name, load func(record.Name) *record.Record) (time.Duration, bool) {
	for i := 0; i < len(names) && i < 2; i++ {
		if rec := load(names[i]); rec != nil {
			return time.Duration(rec.Result.DurationMs) * time.Millisecond, true
		}
	}
	return 0, false
}
