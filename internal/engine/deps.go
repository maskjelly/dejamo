package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/maskjelly/dejamo/internal/config"
	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/sandbox"
	"github.com/maskjelly/dejamo/internal/view"
)

// prepareDeps decides where the tasks of this run get their installed
// dependencies from and, when dejamo installs them itself, runs the setup
// command.
//
// "setup": dejamo ran the configured setup command in the same isolation as
// tasks, from exactly the files that identify it in every key. Only this
// origin is good enough for the ci tier: nothing that was installed by a
// command dejamo did not watch can end up in a result others rely on.
//
// "host": the dependency directories of the work tree are used as found.
func (e *engine) prepareDeps(ctx context.Context) error {
	useSetup := false
	switch e.o.Deps {
	case "setup":
		if e.cfg.Setup == nil {
			return fmt.Errorf("%s has no setup command, so dependencies cannot be installed by dejamo", config.FileName)
		}
		useSetup = true
	case "auto":
		// Whenever the configuration says how to install dependencies, dejamo
		// installs its own copy. The work tree's copy is then never touched,
		// and nothing in it can leak into a result.
		useSetup = e.cfg.Setup != nil
	}
	if sandbox.Namespaced(e.runner) {
		e.exposed = exposedPaths(e.o.Root)
	}
	if useSetup {
		root, err := e.runSetup(ctx)
		if err != nil {
			return err
		}
		e.mountRoot = root
		e.deps = "setup"
	} else {
		e.mountRoot = e.o.Root
		e.deps = "host"
	}
	e.findMounts()
	if len(e.mountDirs) == 0 && e.deps == "host" {
		e.deps = "none"
	}
	if e.runner.MirrorsMounts() && e.deps == "host" {
		// The plain view runner shows the work tree's own dependency
		// directories through symbolic links. A package manager links
		// workspace packages into those directories, and a dependency that
		// follows such a link from its real location ends up in the live
		// work tree, where reads are not seen. Every directory linked that
		// way therefore counts as read in full.
		//
		// With dependencies from setup this cannot happen: the same links
		// lead into the directory setup ran in, which holds nothing but the
		// setup files, and those are part of every key already.
		e.escapes = scanEscapes(e.mountRoot, e.mountDirs, e.mountNames)
		if len(e.escapes) > 0 {
			hint := "add a setup command to " + config.FileName + " so that dejamo installs its own copy"
			if e.cfg.Setup != nil {
				hint = "run without --deps host so that dejamo installs its own copy"
			}
			e.warn(fmt.Sprintf("the work tree's dependencies link back into %s; every file there counts as read by every task (%s)", summarize(e.escapes, 4), hint))
		}
	}
	e.report.Deps = e.deps
	return nil
}

// findMounts locates the dependency directories: a mount name directly
// under the root or under any directory that holds snapshot files. Each must
// be a real directory: a symbolic link could point anywhere on the machine.
func (e *engine) findMounts() {
	e.mountDirs = nil
	all := e.snap.Scope(glob.MustCompile([]string{"**"}))
	for _, d := range all.Dirs() {
		for name := range e.mountNames {
			rel := name
			if d != "" {
				rel = d + "/" + name
			}
			fi, err := os.Lstat(filepath.Join(e.mountRoot, filepath.FromSlash(rel)))
			if err != nil {
				continue
			}
			if !fi.IsDir() {
				e.warn(fmt.Sprintf("%s is not a directory and is not shown to tasks", rel))
				continue
			}
			e.mountDirs = append(e.mountDirs, rel)
		}
	}
	sort.Strings(e.mountDirs)
}

// runSetup returns the directory holding the dependencies installed by the
// setup command.
//
// On a developer's machine the command runs once for a given command, files,
// tools and platform, and later runs find what it installed.
//
// A shared stage vouches for what it runs with, to people who were not
// there. So it uses nothing an earlier job left on the machine: not an
// installed environment, not the download cache or configuration in the
// setup command's home directory. Its environment comes from the setup
// command run now, or from an archive that a trusted record names. On a
// hosted runner, which starts empty, this costs nothing.
//
// One setting is outside this: with home "host" the command is given the
// real home directory, at every stage, and what an earlier job left there
// with it. That setting cannot be combined with namespace isolation, the
// only isolation the default policy accepts results of from CI.
func (e *engine) runSetup(ctx context.Context) (string, error) {
	start := time.Now()
	l1, id := e.envKey()
	shared := e.o.Stage != "local"
	envs := filepath.Join(Home(), "env")
	if err := os.MkdirAll(envs, 0o755); err != nil {
		return "", err
	}
	dir := filepath.Join(envs, id)
	root := filepath.Join(dir, "v", filepath.Base(e.o.Root))
	okFile := filepath.Join(dir, "ok")
	out := &Outcome{Name: "setup", Task: "setup", Key: id}
	e.report.Setup = out

	// One process at a time builds a given environment. A shared stage
	// keeps the lock until the run is over, because the next run of that
	// kind starts by removing what this one is working with.
	lock, err := lockFile(filepath.Join(envs, id+".lock"), true)
	if err != nil {
		return "", err
	}
	if shared {
		e.envLock = lock
	} else {
		defer lock.Close() // which lets go of the lock
	}

	if _, err := os.Stat(okFile); err == nil && !shared {
		now := time.Now()
		os.Chtimes(okFile, now, now) // mark as used, for clean-up by age
		out.Status = StatusHit
		e.emit(Event{Kind: "done", Outcome: out})
		return root, nil
	}
	// An interrupted earlier attempt or, at a shared stage, whatever is there.
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	sweepEnvs(envs, id)
	if e.o.EnvCache != "" && e.restorePack(l1, id, dir) {
		if err := os.WriteFile(okFile, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
			return "", err
		}
		e.report.SetupMs = time.Since(start).Milliseconds()
		out.Status = StatusHit
		out.Why = "unpacked from the cache"
		e.emit(Event{Kind: "done", Outcome: out})
		return root, nil
	}
	// On a developer's machine the setup command's home directory outlives
	// the environments it builds, so that a package manager finds its
	// download cache again when a lockfile changes. Tasks never see it.
	home := filepath.Join(Home(), "setup-home")
	if shared {
		home = filepath.Join(dir, "home")
	}
	tmp := filepath.Join(dir, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	if e.snap.Dir == "" {
		return "", errors.New("setup needs a checked-out work tree")
	}
	files := e.snap.Scope(glob.MustCompile(e.cfg.SetupFiles()))
	if _, err := view.Materialize(files, root); err != nil {
		return "", err
	}
	logFile, logPath, err := e.openLog("setup")
	if err != nil {
		return "", err
	}
	defer logFile.Close()
	out.LogPath = logPath
	e.emit(Event{Kind: "start", Outcome: out})
	spec := sandbox.Spec{
		Name:     "setup",
		ViewRoot: root,
		RepoRoot: e.o.Root,
		Shell:    e.cfg.Setup.Run,
		Env:      e.env("setup", home, tmp, e.cfg.Setup.Env, nil),
		Home:     home,
		Tmp:      tmp,
		ReadOnly: e.exposed,
		Network:  true,
		Stdout:   logFile,
		Stderr:   logFile,
		Timeout:  e.cfg.SetupTimeout(),
	}
	res, err := e.runner.Run(ctx, spec)
	out.Duration = res.Duration
	out.Exit = res.Exit
	e.report.SetupMs = time.Since(start).Milliseconds()
	if err != nil {
		out.Status = StatusError
		out.Err = err
		e.emit(Event{Kind: "done", Outcome: out})
		return "", fmt.Errorf("setup could not run: %w", err)
	}
	if res.Exit != 0 {
		out.Status = StatusFailed
		e.emit(Event{Kind: "done", Outcome: out})
		return "", fmt.Errorf("the setup command failed (exit %d)", res.Exit)
	}
	os.RemoveAll(tmp)
	if shared {
		os.RemoveAll(home)
	}
	if err := os.WriteFile(okFile, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		return "", err
	}
	out.Status = StatusPassed
	e.emit(Event{Kind: "done", Outcome: out})
	// An archive nobody else would trust is not worth the time it takes to
	// make: this job's results stay on this machine, and so would its record.
	if e.o.EnvCache != "" && e.share {
		e.createPack(l1, id, dir)
	}
	return root, nil
}

// lockFile takes the lock that the file at path stands for, creating the
// file if need be. With wait it blocks until the lock is free; without, a
// lock somebody holds is an error. The caller lets go by closing the file.
//
// sweepEnvs removes a lock file together with its environment. A process
// that was waiting for that file would then hold a lock nobody else can
// see, so the file is compared with the one now at path, and taken again
// when they differ.
func lockFile(path string, wait bool) (*os.File, error) {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		for err = syscall.EINTR; err == syscall.EINTR; {
			err = syscall.Flock(int(f.Fd()), how)
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		held, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if now, err := os.Stat(path); err == nil && os.SameFile(held, now) {
			return f, nil
		}
		f.Close()
	}
}

// sweepEnvs removes the environments that no run has used for two weeks: a
// changed lockfile leaves the environment of the old one behind, and each
// can hold gigabytes. It runs when a new environment is about to be built.
func sweepEnvs(envs, keep string) {
	entries, err := os.ReadDir(envs)
	if err != nil {
		return
	}
	now := time.Now()
	cutoff := now.Add(-14 * 24 * time.Hour)
	// The marker's time is the last use; without one the directory is an
	// attempt that never finished.
	unused := func(dir string) bool {
		fi, err := os.Stat(filepath.Join(dir, "ok"))
		if err != nil {
			if fi, err = os.Stat(dir); err != nil {
				return false
			}
		}
		return fi.ModTime().Before(cutoff)
	}
	for _, en := range entries {
		dir := filepath.Join(envs, en.Name())
		switch {
		case !en.IsDir() || en.Name() == keep:
			continue
		case strings.HasSuffix(en.Name(), ".gone"):
			// What a removal that was cut short left behind.
			if fi, err := en.Info(); err == nil && fi.ModTime().Before(now.Add(-time.Hour)) {
				removeLater(dir)
			}
			continue
		case !unused(dir):
			continue
		}
		// Only with the environment's own lock: a run that is building it,
		// or one of a shared stage that still works with it, keeps it. And
		// looked at once more, because a run may have used it meanwhile.
		lock, err := lockFile(dir+".lock", false)
		if err != nil {
			continue
		}
		if unused(dir) {
			discard(dir)
			os.Remove(dir + ".lock")
		}
		lock.Close()
	}
}

// releaseEnv lets the next run have the environment this one held on to.
func (e *engine) releaseEnv() {
	if e.envLock != nil {
		e.envLock.Close()
		e.envLock = nil
	}
}

// envKey identifies the dependency environment: the setup command, the files
// it works from, the programs it is keyed on, the platform, the isolation it
// runs under, the path of the repository, which installed files may mention,
// and whether a shared stage built it, which never takes over what a
// developer's run installed. It returns the key that records about the
// environment are stored under and the short id used for directory and file
// names.
func (e *engine) envKey() (l1, id string) {
	keyDoc, _ := json.Marshal(struct {
		V         int
		Setup     any
		Toolchain [][2]string
		Platform  string
		Isolation string
		Root      string
		Shared    bool
	}{2, e.setupKey, e.tools.identify(e.cfg.Toolchain, e.envPrograms()), e.platform(), e.runner.Name(), e.o.Root, e.o.Stage != "local"})
	sum := sha256.Sum256(keyDoc)
	full := sha256.Sum256(append([]byte("dejamo environment\n"), keyDoc...))
	return hex.EncodeToString(full[:]), hex.EncodeToString(sum[:12])
}

func (e *engine) platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// scanEscapes finds the repository directories that installed dependencies
// link back to: workspace packages, mostly. It looks where package managers
// put such links: at the top of a dependency directory, in the directory a
// store hoists into (node_modules/.pnpm/node_modules) and next to each stored
// package (node_modules/.pnpm/<package>/node_modules).
//
// The view re-aims the links at the top of a dependency directory at itself,
// so a task that starts from its own files stays inside its view. But a
// dependency is found at its real location, and from there the same links
// lead into the work tree.
func scanEscapes(mountRoot string, mountDirs []string, mountNames map[string]bool) []string {
	found := map[string]bool{}
	note := func(dir, link string) {
		target, err := os.Readlink(link)
		if err != nil {
			return
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		rel, err := filepath.Rel(mountRoot, filepath.Clean(target))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return
		}
		rel = filepath.ToSlash(rel)
		for _, part := range strings.Split(rel, "/") {
			if mountNames[part] {
				return // stays inside a dependency directory
			}
		}
		if rel == "." {
			rel = ""
		}
		found[rel] = true
	}
	scanDeps := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, en := range entries {
			p := filepath.Join(dir, en.Name())
			switch {
			case en.Type()&os.ModeSymlink != 0:
				note(dir, p)
			case en.IsDir() && strings.HasPrefix(en.Name(), "@"):
				scoped, err := os.ReadDir(p)
				if err != nil {
					continue
				}
				for _, s := range scoped {
					if s.Type()&os.ModeSymlink != 0 {
						note(p, filepath.Join(p, s.Name()))
					}
				}
			}
		}
	}
	for _, m := range mountDirs {
		mountDir := filepath.Join(mountRoot, filepath.FromSlash(m))
		scanDeps(mountDir)
		for _, storeName := range []string{".pnpm", ".bun"} {
			storeDir := filepath.Join(mountDir, storeName)
			pkgs, err := os.ReadDir(storeDir)
			if err != nil {
				continue
			}
			for _, pkg := range pkgs {
				if !pkg.IsDir() {
					continue
				}
				if mountNames[pkg.Name()] {
					scanDeps(filepath.Join(storeDir, pkg.Name())) // the hoisting directory
					continue
				}
				for name := range mountNames {
					scanDeps(filepath.Join(storeDir, pkg.Name(), name))
				}
			}
		}
	}
	out := make([]string, 0, len(found))
	for d := range found {
		out = append(out, d)
	}
	sort.Strings(out)
	// Keep only the outermost directories.
	var top []string
	for _, d := range out {
		covered := false
		for _, t := range top {
			if t == "" || d == t || strings.HasPrefix(d, t+"/") {
				covered = true
				break
			}
		}
		if !covered {
			top = append(top, d)
		}
	}
	return top
}

// summarize joins the first few names and counts the rest.
func summarize(names []string, max int) string {
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:max], ", "), len(names)-max)
}

// systemDirs are always visible, read-only, under namespace isolation.
var systemDirs = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/etc", "/opt", "/nix"}

// Directories in a home directory that are never shown to a task as a whole,
// because credentials live there. A tool directory inside one of them is
// shown on its own.
var guardedHomeDirs = map[string]bool{
	".local": true, ".config": true, ".cache": true, "Library": true, ".ssh": true, ".gnupg": true, ".aws": true,
	".azure": true, ".docker": true, ".kube": true, ".git": true, "work": true, "actions-runner": true, "runners": true,
}

// exposedPaths lists the host directories, beyond the system ones, that an
// isolated task needs in order to find its tools: the directories on PATH
// and the tool installations that well-known variables point to. For a tool
// installed in the home directory the installation's top directory is
// shown (~/.cargo, not just ~/.cargo/bin), because launchers there refer to
// their neighbours.
func exposedPaths(repoRoot string) []string {
	home, _ := os.UserHomeDir()
	seen := map[string]bool{}
	var out []string
	add := func(p string, widen bool) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			return
		}
		for _, s := range systemDirs {
			if p == s || strings.HasPrefix(p, s+"/") {
				return
			}
		}
		if home != "" && strings.HasPrefix(p, home+"/") {
			rest := strings.Split(p[len(home)+1:], "/")
			switch {
			case guardedHomeDirs[rest[0]] && len(rest) == 1:
				return
			case guardedHomeDirs[rest[0]]:
				// only the directory itself
			case widen:
				p = filepath.Join(home, rest[0])
			}
		}
		// Never a directory that contains the home directory, the
		// repository or dejamo's own state, and nothing inside the repository.
		for _, keep := range []string{home, repoRoot, Home(), filepath.Dir(KeyPath())} {
			if keep == "" {
				continue
			}
			if p == keep || strings.HasPrefix(keep, p+"/") {
				return
			}
		}
		if strings.HasPrefix(p, repoRoot+"/") || p == "/" {
			return
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		add(dir, true)
		if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
			add(real, true)
		}
	}
	for _, name := range config.DefaultPassEnv {
		if v := os.Getenv(name); v != "" && filepath.IsAbs(v) {
			add(v, false)
		}
	}
	if d := corepackCache(home); d != "" {
		add(d, false)
	}
	sort.Strings(out)
	return out
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
