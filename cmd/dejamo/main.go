// Command dejamo runs each check of a repository once: it records which files
// a check read and reuses the result for as long as none of them change.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/maskjelly/dejamo/internal/config"
	"github.com/maskjelly/dejamo/internal/engine"
	"github.com/maskjelly/dejamo/internal/fsx"
	"github.com/maskjelly/dejamo/internal/gitx"
	"github.com/maskjelly/dejamo/internal/report"
	"github.com/maskjelly/dejamo/internal/sandbox"
	"github.com/maskjelly/dejamo/internal/trust"
	"github.com/maskjelly/dejamo/internal/view"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

// removeCommand is the command a run starts to remove its directories in
// the background. It is not part of the command line people use.
const removeCommand = "__remove"

// selfRemover is this program's own removeCommand, as a command line. Only
// main sets it: run is also called by tests, whose executable is the test
// binary, and that must never be started as if it were dejamo.
var selfRemover []string

const usage = `dejamo runs each check once.

A check runs in a private copy of the repository. dejamo records which files
it read and signs the result. While those files stay the same, the result is
reused: on your machine, on the pull request, in the merge queue and on main.

Usage:
  dejamo run [task...]       run the checks that have no trusted result yet
  dejamo plan [task...]      show what would run, and why, without running it
  dejamo explain [task...]   show what a result depends on, or why none applies
  dejamo init                write a starting dejamo.json for this repository
  dejamo key                 show this machine's signing key
  dejamo doctor              check what this machine supports
  dejamo env                 name the dependency environment this content needs
  dejamo version

A task is named as in dejamo.json. One group of a split task can be named too,
quoted for the shell: dejamo run 'test[2/8]'.

Flags of run, plan and explain:
  --stage local|pr|queue|main   whose results count (default: from the CI event, else local)
  --store SPEC                  where results are shared, e.g. git:origin (repeatable)
  --policy-rev REV              the commit whose dejamo.json says whose results count, e.g.
                                origin/main; required at the stages pr, queue and main
  --expect-tools LIST           stop unless the programs in the keys are these (the tools
                                value of plan --github-output)
  --json                        machine-readable output on standard output
  -v, --verbose                 more detail
  --no-color                    plain text even on a terminal
  -C DIR                        run as if started in DIR (also for init and doctor)

Flags of run:
  -j, --jobs N         run up to N tasks at once (default: number of CPUs)
  --force              run even when a trusted result exists
  --isolation MODE     auto, ns (Linux namespaces) or view (default: auto)
  --deps MODE          auto, setup (install with the setup command) or host (use the work tree's)
  --shard I/N          run only this share of the missing tasks
  --summary FILE       append a Markdown summary to FILE
  --env-cache DIR      keep the installed dependencies as an archive in DIR, and
                       use an archive found there if a trusted result names it
  --keep               keep the private copies for inspection

Flags of plan:
  --tree REV           plan a commit without checking it out
  --exit-code          exit 3 when something would run
  --shards N           with --github-output: split the missing tasks into at most N jobs
  --github-output      append hits, misses, matrix and tools to $GITHUB_OUTPUT

Flags of explain:
  --files              list every file a result depends on

Flags of env (also --stage, --store, --isolation, --deps, --policy-rev, -C):
  --github-output      append env=ID and packs=DIGESTS to $GITHUB_OUTPUT: the archives
                       that trusted results name for the environment, newest first

Exit status: 0 every check has a passing result; 1 a check failed or could
not be run; 2 dejamo could not start (wrong usage or configuration);
3 (plan --exit-code) something would run.
`

func main() {
	if sandbox.IsInit(os.Args) {
		os.Exit(sandbox.InitMain(os.Args))
	}
	if exe, err := os.Executable(); err == nil {
		selfRemover = []string{exe, removeCommand}
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type common struct {
	dir       string
	stage     string
	stores    multiFlag
	policyRev string
	jsonOut   bool
	verbose   bool
	noColor   bool
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.dir, "C", "", "")
	fs.StringVar(&c.stage, "stage", "", "")
	fs.Var(&c.stores, "store", "")
	fs.StringVar(&c.policyRev, "policy-rev", "", "")
	fs.BoolVar(&c.jsonOut, "json", false, "")
	fs.BoolVar(&c.verbose, "v", false, "")
	fs.BoolVar(&c.verbose, "verbose", false, "")
	fs.BoolVar(&c.noColor, "no-color", false, "")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, rest := args[0], args[1:]
	var err error
	code := 0
	switch cmd {
	case "run":
		code, err = cmdRun(rest, stdout, stderr)
	case "plan":
		code, err = cmdPlan(rest, stdout, stderr, false)
	case "explain":
		code, err = cmdPlan(rest, stdout, stderr, true)
	case "init":
		err = cmdInit(rest, stdout)
	case "key":
		if err = noArgs(cmd, rest); err == nil {
			err = cmdKey(stdout)
		}
	case "doctor":
		err = cmdDoctor(rest, stdout)
	case "env":
		code, err = cmdEnv(rest, stdout)
	case "version", "--version", "-V":
		if err = noArgs(cmd, rest); err == nil {
			fmt.Fprintf(stdout, "dejamo %s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
		}
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
	case removeCommand:
		// Not for people: a run starts this, detached, to remove its
		// directories once no run is active. See engine.RemoveWhenIdle.
		if len(rest) != 2 {
			return 2
		}
		if engine.RemoveWhenIdle(rest[0], rest[1]) != nil {
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "dejamo: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		fmt.Fprintln(stderr, report.Lines("dejamo: "+err.Error(), onGitHub()))
		if errors.Is(err, config.ErrNoConfig) {
			fmt.Fprintln(stderr, "      run `dejamo init` to create one")
		}
		return 2
	}
	return code
}

// noArgs refuses arguments for a command that takes none, except a request
// for help.
func noArgs(cmd string, args []string) error {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			return flag.ErrHelp
		}
	}
	if len(args) > 0 {
		return fmt.Errorf("%s takes no arguments", cmd)
	}
	return nil
}

// parse lets flags and task names come in any order.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

func repoRoot(dir string) (string, error) {
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			return "", err
		}
	}
	root, err := gitx.Root(dir)
	if err != nil {
		return "", fmt.Errorf("%s is not inside a git repository", dir)
	}
	return root, nil
}

func detectStage(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if s := os.Getenv("DEJAMO_STAGE"); s != "" {
		return s
	}
	switch os.Getenv("GITHUB_EVENT_NAME") {
	case "":
		return "local"
	case "pull_request", "pull_request_target":
		return "pr"
	case "merge_group":
		return "queue"
	}
	// Any other event of a CI job: a push, a schedule, a manual start. It
	// is the main stage only on the default branch. Elsewhere it is held
	// to the same rule as a pull request; a CI job never gets the looser
	// rules of a developer's machine.
	if def := defaultBranch(); def != "" && os.Getenv("GITHUB_REF") == "refs/heads/"+def {
		return "main"
	}
	return "pr"
}

// defaultBranch reads the repository's default branch from the event that
// started the job. The runner writes that file; the change under test cannot.
func defaultBranch() string {
	data, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		return ""
	}
	var ev struct {
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}
	return ev.Repository.DefaultBranch
}

// onGitHub reports whether output goes to a GitHub Actions job log.
func onGitHub() bool { return os.Getenv("GITHUB_ACTIONS") == "true" }

func useColor(w io.Writer, off bool) bool {
	if off || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	if os.Getenv("FORCE_COLOR") != "" || os.Getenv("GITHUB_ACTIONS") == "true" {
		return true
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func cmdRun(args []string, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var c common
	c.register(fs)
	var (
		jobs      = fs.Int("j", 0, "")
		force     = fs.Bool("force", false, "")
		isolation = fs.String("isolation", "auto", "")
		deps      = fs.String("deps", "auto", "")
		shard     = fs.String("shard", "", "")
		summary   = fs.String("summary", "", "")
		keep      = fs.Bool("keep", false, "")
		envCache  = fs.String("env-cache", "", "")
		expect    = fs.String("expect-tools", "", "")
	)
	fs.IntVar(jobs, "jobs", 0, "")
	tasks, err := parse(fs, args)
	if err != nil {
		return 2, err
	}
	root, err := repoRoot(c.dir)
	if err != nil {
		return 2, err
	}
	o := engine.Options{
		Root: root, Stage: detectStage(c.stage), Tasks: tasks, Jobs: *jobs, Force: *force, Isolation: *isolation, Deps: *deps,
		Keep: *keep, PolicyRev: c.policyRev, ExpectTools: *expect, Stores: c.stores, Version: version,
	}
	o.Remover = selfRemover
	if *envCache != "" {
		if o.EnvCache, err = filepath.Abs(*envCache); err != nil {
			return 2, err
		}
	}
	if *shard != "" {
		if _, err := fmt.Sscanf(*shard, "%d/%d", &o.Shard, &o.ShardN); err != nil || o.ShardN < 1 || o.Shard < 1 || o.Shard > o.ShardN {
			return 2, fmt.Errorf("--shard wants I/N with 1 <= I <= N, got %q", *shard)
		}
	}
	human := stdout
	if c.jsonOut {
		human = stderr
	}
	p := &report.Printer{W: human, Color: useColor(human, c.noColor), Verbose: c.verbose, GitHub: onGitHub()}
	o.Progress = func(ev engine.Event) {
		if ev.Kind == "planned" {
			names := make([]string, len(ev.Report.Outcomes))
			for i, oc := range ev.Report.Outcomes {
				names[i] = oc.Name
			}
			p.Prepare(names)
			return
		}
		p.Event(ev)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := engine.Run(ctx, o)
	if err != nil {
		return 2, err
	}
	p.Summary(rep)
	if c.jsonOut {
		stdout.Write(report.JSON(rep))
	}
	if *summary != "" {
		if err := appendFile(*summary, report.Markdown(rep)); err != nil {
			fmt.Fprintln(stderr, "dejamo: summary not written: "+err.Error())
		}
	}
	if rep.OK() {
		return 0, nil
	}
	return 1, nil
}

func cmdPlan(args []string, stdout, stderr io.Writer, explain bool) (int, error) {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var c common
	c.register(fs)
	var (
		tree     = fs.String("tree", "", "")
		exitCode = fs.Bool("exit-code", false, "")
		shards   = fs.Int("shards", 1, "")
		ghOut    = fs.Bool("github-output", false, "")
		files    = fs.Bool("files", false, "")
		expect   = fs.String("expect-tools", "", "")
	)
	tasks, err := parse(fs, args)
	if err != nil {
		return 2, err
	}
	if *shards < 1 {
		return 2, fmt.Errorf("--shards wants a number of jobs, at least 1, got %d", *shards)
	}
	if explain && (*tree != "" || *exitCode || *ghOut) {
		return 2, errors.New("--tree, --exit-code and --github-output belong to plan")
	}
	if !explain && *files {
		return 2, errors.New("--files belongs to explain")
	}
	root, err := repoRoot(c.dir)
	if err != nil {
		return 2, err
	}
	o := engine.Options{
		Root: root, Stage: detectStage(c.stage), Tasks: tasks, TreeRev: *tree, PlanOnly: true,
		PolicyRev: c.policyRev, ExpectTools: *expect, Stores: c.stores, Version: version,
	}
	human := stdout
	if c.jsonOut {
		human = stderr
	}
	p := &report.Printer{W: human, Color: useColor(human, c.noColor), Verbose: c.verbose || explain, GitHub: onGitHub()}
	o.Progress = func(ev engine.Event) {
		if ev.Kind == "snapshot" {
			p.Event(ev)
		}
	}
	rep, err := engine.Run(context.Background(), o)
	if err != nil {
		return 2, err
	}
	if explain {
		explainReport(human, rep, *files)
	} else {
		p.Plan(rep)
	}
	p.Summary(rep)
	if c.jsonOut {
		if explain {
			stdout.Write(report.JSONWithInputs(rep))
		} else {
			stdout.Write(report.JSON(rep))
		}
	}
	counts := rep.Counts()
	if *ghOut {
		path := os.Getenv("GITHUB_OUTPUT")
		if path == "" {
			return 2, errors.New("--github-output needs the GITHUB_OUTPUT variable")
		}
		misses := counts[engine.StatusMiss]
		n := min(*shards, misses)
		// A task belongs to shard (position mod n) + 1. Only shards that
		// own a missing task get a job. With nothing missing there is no
		// shard and no job.
		owns := make([]bool, n)
		for _, o := range rep.Outcomes {
			if o.Status == engine.StatusMiss {
				owns[o.Index%n] = true
			}
		}
		matrix := make([]string, 0, n)
		for i := 1; i <= n; i++ {
			if owns[i-1] {
				matrix = append(matrix, fmt.Sprintf("%d/%d", i, n))
			}
		}
		mj, _ := json.Marshal(matrix)
		out := fmt.Sprintf("hits=%d\nmisses=%d\nmatrix=%s\ntools=%s\n", counts[engine.StatusHit], misses, mj, engine.ToolsLine(rep.Tools))
		if err := appendFile(path, out); err != nil {
			return 2, err
		}
	}
	if *exitCode && !rep.OK() {
		return 3, nil
	}
	return 0, nil
}

// cmdEnv prints the id of the dependency environment the work tree needs,
// so that a CI job can fetch the matching archive before it runs anything.
// It reads files and hashes them; it runs nothing from the repository.
func cmdEnv(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	var c common
	fs.StringVar(&c.dir, "C", "", "")
	fs.StringVar(&c.stage, "stage", "", "")
	fs.Var(&c.stores, "store", "")
	fs.StringVar(&c.policyRev, "policy-rev", "", "")
	var (
		isolation = fs.String("isolation", "auto", "")
		deps      = fs.String("deps", "auto", "")
		ghOut     = fs.Bool("github-output", false, "")
	)
	if rest, err := parse(fs, args); err != nil {
		return 2, err
	} else if len(rest) > 0 {
		return 2, fmt.Errorf("env takes no arguments, got %q", rest[0])
	}
	root, err := repoRoot(c.dir)
	if err != nil {
		return 2, err
	}
	rep, err := engine.Run(context.Background(), engine.Options{
		Root: root, Stage: detectStage(c.stage), Isolation: *isolation, Deps: *deps, PolicyRev: c.policyRev, Stores: c.stores, Version: version, EnvOnly: true,
	})
	if err != nil {
		return 2, err
	}
	if *ghOut {
		path := os.Getenv("GITHUB_OUTPUT")
		if path == "" {
			return 2, errors.New("--github-output needs the GITHUB_OUTPUT variable")
		}
		// Both values are hexadecimal: nothing in them can start a line of
		// its own in the file.
		if err := appendFile(path, "env="+rep.EnvID+"\npacks="+strings.Join(rep.Packs, ",")+"\n"); err != nil {
			return 2, err
		}
	}
	if rep.EnvID != "" {
		fmt.Fprintln(stdout, rep.EnvID)
	}
	return 0, nil
}

func explainReport(out io.Writer, rep *engine.Report, files bool) {
	// Names, paths and what a record says about itself come from the
	// repository and the store: they are printed as text and nothing else.
	w := safeWriter{out, onGitHub()}
	q := report.Field
	for _, o := range rep.Outcomes {
		fmt.Fprintf(w, "\n%s\n  key        %s\n", q(o.Name), o.Key)
		if o.Status != engine.StatusHit {
			fmt.Fprintf(w, "  would run  %s\n", q(o.Why))
			continue
		}
		r := o.Record
		fmt.Fprintf(w, "  reused     result %s\n", r.ID()[:16])
		fmt.Fprintf(w, "  made       %s at stage %s, commit %s\n", q(r.Origin.Time), q(r.Origin.Stage), q(short(r.Origin.Commit)))
		if r.Origin.Run != "" {
			fmt.Fprintf(w, "  run        %s\n", q(r.Origin.Run))
		}
		fmt.Fprintf(w, "  vouched by %s (tier %s), isolation %s, dependencies %s\n", q(o.Signer), q(o.Tier), q(r.Executor.Isolation), q(orDash(r.Executor.Deps)))
		fmt.Fprintf(w, "  depends on %d of %s and the entry lists of %s\n", len(r.Manifest.Files), report.Count(o.Scope, "file"), report.CountOf(len(r.Manifest.Dirs), "directory", "directories"))
		if r.Manifest.Tracker != "atime" {
			fmt.Fprintf(w, "  note       reads were not observed (%s), so the whole scope counts\n", q(r.Manifest.Tracker))
		}
		if files {
			for _, f := range r.Manifest.Files {
				fmt.Fprintf(w, "    %s\n", q(f[0]))
			}
		} else if n := len(r.Manifest.Files); n > 0 {
			top := map[string]int{}
			for _, f := range r.Manifest.Files {
				d := f[0]
				if i := strings.IndexByte(d, '/'); i >= 0 {
					d = d[:i] + "/"
				}
				top[d]++
			}
			keys := make([]string, 0, len(top))
			for k := range top {
				keys = append(keys, k)
			}
			sort.Slice(keys, func(i, j int) bool {
				return top[keys[i]] > top[keys[j]] || top[keys[i]] == top[keys[j]] && keys[i] < keys[j]
			})
			if len(keys) > 8 {
				keys = keys[:8]
			}
			parts := make([]string, len(keys))
			for i, k := range keys {
				parts[i] = q(k) + " " + strconv.Itoa(top[k])
			}
			fmt.Fprintf(w, "  files in   %s (use --files to list them)\n", strings.Join(parts, ", "))
		}
	}
	fmt.Fprintln(w)
}

// safeWriter passes each formatted write through report.Lines.
type safeWriter struct {
	w      io.Writer
	github bool
}

func (s safeWriter) Write(b []byte) (int, error) {
	if _, err := io.WriteString(s.w, report.Lines(string(b), s.github)); err != nil {
		return 0, err
	}
	return len(b), nil
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return orDash(s)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func appendFile(path, text string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func cmdKey(stdout io.Writer) error {
	k, err := trust.LoadOrCreateKey(engine.KeyPath())
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "key id   %s\npublic   %s\nfile     %s\n\n", k.ID, k.PublicString(), engine.KeyPath())
	fmt.Fprintf(stdout, "Results signed with this key count on this machine only. To let others\nreuse them at the local stage, add the key to the trust section of %s:\n\n", config.FileName)
	fmt.Fprintf(stdout, "  \"trust\": {\"keys\": [{\"name\": \"NAME\", \"public\": %q, \"tier\": \"dev\"}]}\n", k.PublicString())
	return nil
}

func cmdDoctor(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	var c common
	fs.StringVar(&c.dir, "C", "", "")
	fs.StringVar(&c.stage, "stage", "", "")
	if rest, err := parse(fs, args); err != nil {
		return err
	} else if len(rest) > 0 {
		return fmt.Errorf("doctor takes no arguments, got %q", rest[0])
	}
	row := func(name, value string) { fmt.Fprintf(stdout, "%-12s %s\n", name, value) }
	row("dejamo", fmt.Sprintf("%s %s/%s", version, runtime.GOOS, runtime.GOARCH))
	if out, err := gitx.Run("", "--version"); err == nil {
		row("git", strings.TrimSpace(strings.TrimPrefix(string(out), "git version ")))
	} else {
		row("git", "NOT FOUND: dejamo needs git")
	}
	root, err := repoRoot(c.dir)
	if err != nil {
		row("repository", "not inside a git repository")
	} else {
		row("repository", root)
		data, err := os.ReadFile(filepath.Join(root, config.FileName))
		switch {
		case os.IsNotExist(err):
			row("config", "no "+config.FileName+" (run `dejamo init`)")
		case err != nil:
			row("config", err.Error())
		default:
			if cfg, err := config.Parse(data); err != nil {
				row("config", "INVALID: "+err.Error())
			} else {
				setup := "no setup command"
				if cfg.Setup != nil {
					setup = "setup: " + cfg.Setup.Run
				}
				row("config", fmt.Sprintf("%s, %s", report.Count(len(cfg.Tasks), "task"), setup))
				var trusted []string
				if cfg.Trust != nil && cfg.Trust.GitHub != nil {
					trusted = append(trusted, "GitHub Actions results from "+cfg.Trust.GitHub.Repository+" via "+strings.Join(cfg.Trust.GitHub.Workflows, ", "))
				}
				if cfg.Trust != nil && len(cfg.Trust.Keys) > 0 {
					trusted = append(trusted, report.Count(len(cfg.Trust.Keys), "listed key"))
				}
				if len(trusted) == 0 {
					trusted = []string{"no trust section: only this machine's own results are reused"}
				}
				row("trust", strings.Join(trusted, "; "))
				if _, err := cfg.Instances(cfg.TaskNames(), nil); err != nil {
					row("", "INVALID: "+err.Error())
				}
			}
		}
	}
	home := engine.Home()
	os.MkdirAll(home, 0o755)
	if probe, err := os.MkdirTemp(home, ".doctor-"); err == nil {
		src := filepath.Join(probe, "a")
		os.WriteFile(src, []byte("x"), 0o644)
		if fsx.CanClone(src, filepath.Join(probe, "b")) {
			row("copies", "copy-on-write clones (private copies cost no disk space)")
		} else {
			row("copies", "full copies (this filesystem cannot clone files)")
		}
		filtered := false
		if r, err := sandbox.Select("ns"); err == nil && r.Name() == "ns" {
			filtered = true
		}
		switch {
		case !view.TrackerWorks(probe):
			row("reads", "NOT tracked on this filesystem: results depend on a check's whole scope")
			row("", "the filesystem holding "+home+" does not record access times (mounted noatime?)")
			row("", "fix: set DEJAMO_HOME to a directory on a disk mounted with relatime or strictatime, or on tmpfs")
		case !filtered && view.CopiesHideReads(probe):
			row("reads", "NOT tracked: here a file can be copied without being seen as read (XFS, Btrfs, overlayfs)")
			row("", "without the Linux sandbox nothing stops that, so results depend on a check's whole scope")
			row("", "fix: enable the sandbox (see isolation below), or set DEJAMO_HOME to a directory on ext4 or tmpfs")
		default:
			row("reads", "tracked by access time: results depend only on the files a check read")
		}
		os.RemoveAll(probe)
	}
	if _, err := sandbox.Select("ns"); err != nil {
		row("isolation", "view only: "+err.Error())
		row("", "results made here cannot reach the ci tier")
		if inContainer() {
			row("", "in a container, the sandbox needs: --security-opt seccomp=unconfined --security-opt apparmor=unconfined")
			row("", "  --security-opt systempaths=unconfined (Docker, Podman), or a container runtime that allows user namespaces")
		}
	} else if r, _ := sandbox.Select("ns"); r.Name() != "ns" {
		row("isolation", r.Name()+": Linux namespaces without the system call filter (DEJAMO_NO_SECCOMP=1)")
		row("", "results made here cannot reach the ci tier")
	} else {
		row("isolation", "ns: Linux namespaces are available")
	}
	stage := detectStage(c.stage)
	row("stage", stage)
	if trust.GitHubSignerFromEnv() != nil {
		row("signing", "GitHub Actions ID token")
	} else if k, err := trust.LoadOrCreateKey(engine.KeyPath()); err == nil {
		row("signing", "this machine's key "+k.ID)
	} else {
		row("signing", "FAILED: "+err.Error())
	}
	row("state", home)
	return nil
}

func cmdInit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	var c common
	fs.StringVar(&c.dir, "C", "", "")
	if rest, err := parse(fs, args); err != nil {
		return err
	} else if len(rest) > 0 {
		return fmt.Errorf("init takes no arguments, got %q", rest[0])
	}
	root, err := repoRoot(c.dir)
	if err != nil {
		return err
	}
	target := filepath.Join(root, config.FileName)
	if _, err := os.Stat(target); err == nil {
		return fmt.Errorf("%s already exists", target)
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(root, name))
		return err == nil
	}
	type task = map[string]any
	doc := map[string]any{}
	tasks := map[string]any{}
	switch {
	case exists("package.json"):
		pm, install := "npm", "npm ci"
		switch {
		case exists("pnpm-lock.yaml"):
			pm, install = "pnpm", "pnpm install --frozen-lockfile"
		case exists("yarn.lock"):
			pm, install = "yarn", "yarn install --immutable"
		case exists("bun.lock"), exists("bun.lockb"):
			pm, install = "bun", "bun install --frozen-lockfile"
		}
		doc["setup"] = install
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if data, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
			json.Unmarshal(data, &pkg)
		}
		for _, name := range []string{"lint", "typecheck", "type-check", "check-types", "check", "test", "build"} {
			if _, ok := pkg.Scripts[name]; ok {
				tasks[name] = pm + " run " + name
			}
		}
	case exists("go.mod"):
		doc["mounts"] = []string{".gomodcache"}
		doc["setup"] = "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-modcacherw go mod download"
		tasks["vet"] = "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-mod=mod GOPROXY=off go vet ./..."
		tasks["test"] = "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-mod=mod GOPROXY=off go test ./..."
	}
	if len(tasks) == 0 {
		tasks["check"] = "echo replace this with a real check"
	}
	doc["tasks"] = tasks
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if _, err := config.Parse(data); err != nil {
		return fmt.Errorf("generated configuration is invalid: %w", err)
	}
	if err := os.WriteFile(target, append(data, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote %s with %s\n", target, report.Count(len(tasks), "task"))
	fmt.Fprintln(stdout, "next: `dejamo run`, then `dejamo run` again to see the results reused")
	_ = task{}
	return nil
}

// inContainer reports whether dejamo seems to run in a Docker or Podman
// container. It only decides which advice doctor gives.
func inContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}
