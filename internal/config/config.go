// Package config reads dejamo.json and expands its tasks into the instances a
// run executes.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/maskjelly/dejamo/internal/glob"
	"github.com/maskjelly/dejamo/internal/trust"
)

// FileName is the configuration file at the repository root.
const FileName = "dejamo.json"

// File is the parsed configuration.
type File struct {
	// Scope lists what tasks may see, as globs relative to the repository
	// root. Default: everything git tracks or would track.
	Scope []string `json:"scope,omitempty"`
	// Always lists files whose content is part of every task's key whether
	// or not the task reads them. Lockfiles and toolchain version files are
	// included by default.
	Always []string `json:"always,omitempty"`
	// Env lists environment variables that tasks receive and that are part
	// of their key.
	Env []string `json:"env,omitempty"`
	// PassEnv lists environment variables that tasks receive but that are
	// not part of their key: locations of tool installations and caches.
	PassEnv []string `json:"passEnv,omitempty"`
	// Mounts lists directory names that are linked into views instead of
	// being snapshotted, because a lockfile identifies their content.
	// Default: node_modules.
	Mounts []string `json:"mounts,omitempty"`
	// Toolchain lists programs, by name, whose executable is part of every
	// key: "node", "go". dejamo finds each on PATH and hashes the file; it
	// never runs it. A program that is a version-switching shim hashes the
	// same for every version; the version file the shim reads is in Always
	// by default.
	Toolchain []string `json:"toolchain,omitempty"`
	// Setup installs dependencies. dejamo runs it itself, in the same
	// isolation as tasks, and tasks then see what it installed.
	Setup *Setup `json:"setup,omitempty"`
	// Existence says which directories' entry lists a result depends on:
	// "ancestors" (default) for every directory above a file that was read,
	// "listed" for only the directories the task listed, "scope" for every
	// directory the task could see.
	Existence string `json:"existence,omitempty"`
	// Home is "empty" (default) to give tasks an empty home directory, or
	// "host" to let them use the real one.
	Home string `json:"home,omitempty"`
	// Tasks maps a task name to its definition.
	Tasks map[string]*Task `json:"tasks"`
	// Store lists where records are kept. Default: a directory inside the
	// repository's git directory.
	Store []string `json:"store,omitempty"`
	// Trust says whose records count at which stage.
	Trust *trust.Policy `json:"trust,omitempty"`
}

// Setup is the command that installs dependencies into the mount
// directories, and the files it works from.
type Setup struct {
	// Run is the command line, run by /bin/sh -c at the repository root of
	// a view that holds only Files. It may use the network.
	Run string `json:"run"`
	// Files adds to the files the command sees: package manifests,
	// lockfiles and package-manager settings are included by default.
	Files []string `json:"files,omitempty"`
	// Env lists environment variables the command receives, such as a
	// registry token. They are not part of any key.
	Env []string `json:"env,omitempty"`
	// Timeout stops the command after a duration. Default: 30m.
	Timeout string `json:"timeout,omitempty"`
}

// UnmarshalJSON lets setup be written as just its command line.
func (s *Setup) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &s.Run)
	}
	type plain Setup
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(s))
}

// DefaultSetupFiles are what a dependency install works from.
var DefaultSetupFiles = []string{
	"**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json", "**/pnpm-lock.yaml", "**/pnpm-workspace.yaml",
	"**/yarn.lock", "**/bun.lock", "**/bun.lockb", "**/.npmrc", "**/.yarnrc", "**/.yarnrc.yml", "**/bunfig.toml",
	"**/.pnpmfile.cjs", "**/.node-version", "**/.nvmrc", "**/.tool-versions", "patches/**", ".yarn/patches/**",
	".yarn/plugins/**", ".yarn/releases/**",
	"**/go.mod", "**/go.sum", "go.work", "go.work.sum",
	"**/pyproject.toml", "**/uv.lock", "**/poetry.lock", "**/pdm.lock", "**/requirements*.txt", "**/constraints*.txt",
	"**/Pipfile", "**/Pipfile.lock", "**/.python-version",
	"**/Cargo.toml", "**/Cargo.lock", "**/rust-toolchain.toml", "**/rust-toolchain",
	"**/Gemfile", "**/Gemfile.lock", "**/.ruby-version", "**/composer.json", "**/composer.lock",
}

// SetupFiles returns the patterns that select the setup command's files.
func (f *File) SetupFiles() []string {
	if f.Setup == nil {
		return nil
	}
	return concat(DefaultSetupFiles, f.Setup.Files)
}

// SetupTimeout returns the setup command's time limit.
func (f *File) SetupTimeout() time.Duration {
	if f.Setup != nil && f.Setup.Timeout != "" {
		if d, err := time.ParseDuration(f.Setup.Timeout); err == nil && d > 0 {
			return d
		}
	}
	return 30 * time.Minute
}

// EnvNames returns every environment variable name the configuration asks
// tasks or setup to receive.
func (f *File) EnvNames() []string {
	names := concat(f.Env, f.PassEnv)
	if f.Setup != nil {
		names = append(names, f.Setup.Env...)
	}
	for _, t := range f.Tasks {
		names = append(names, t.Env...)
	}
	return sortedUnique(names)
}

// Task is one named check.
type Task struct {
	// Run is the command line, run by /bin/sh -c.
	Run string `json:"run"`
	// Cwd is the working directory, relative to the repository root.
	Cwd string `json:"cwd,omitempty"`
	// Scope narrows what this task may see. Default: the file's scope.
	Scope []string `json:"scope,omitempty"`
	// Always adds files that count for this task even when unread.
	Always []string `json:"always,omitempty"`
	// Env adds keyed environment variables for this task.
	Env []string `json:"env,omitempty"`
	// Split runs the command once per group of files instead of once.
	Split *Split `json:"split,omitempty"`
	// Portable says the result does not depend on the operating system or
	// CPU architecture, so a result from one platform counts on another.
	Portable bool `json:"portable,omitempty"`
	// Network allows network access under namespace isolation.
	Network bool `json:"network,omitempty"`
	// Cpus is how many of the run's job slots the task takes while it
	// runs: default 1, -1 for all of them.
	Cpus int `json:"cpus,omitempty"`
	// Timeout stops the command after a duration such as "10m".
	Timeout string `json:"timeout,omitempty"`
	// Needs names tasks that must pass before this one starts.
	Needs []string `json:"needs,omitempty"`
	// Inputs is "observed" (default) to key the task on the files it is
	// seen to read, or "scope" to key it on every file of its scope. Use
	// "scope" for a check that depends on files without reading them, such
	// as one that looks only at file sizes or permissions.
	Inputs string `json:"inputs,omitempty"`
}

// Split describes how a task is divided over files.
type Split struct {
	// Files selects the files, as globs relative to the repository root.
	Files []string `json:"files"`
	// Buckets is the number of groups files are hashed into. A file's group
	// depends only on its path, so adding a file never moves another file.
	Buckets int `json:"buckets,omitempty"`
	// By is "bucket" (default), "file" for one instance per file, or "dir"
	// for one instance per directory that holds matching files, or with
	// Buckets, per group of such directories.
	By string `json:"by,omitempty"`
}

// UnmarshalJSON lets a task be written as just its command line.
func (t *Task) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &t.Run)
	}
	type plain Task
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(t))
}

// DefaultAlways are the files that identify installed dependencies and
// toolchain versions.
var DefaultAlways = []string{
	"**/package-lock.json", "**/npm-shrinkwrap.json", "**/pnpm-lock.yaml", "**/yarn.lock", "**/bun.lock", "**/bun.lockb",
	"**/.node-version", "**/.nvmrc", "**/.tool-versions", "**/.python-version", "**/rust-toolchain.toml", "**/rust-toolchain",
	"**/go.sum", "**/Cargo.lock", "**/uv.lock", "**/poetry.lock", "**/Gemfile.lock", "**/composer.lock",
}

// DefaultPassEnv are variables that only say where tools and their caches
// live on this machine.
var DefaultPassEnv = []string{
	"COREPACK_HOME", "PNPM_HOME", "BUN_INSTALL", "VOLTA_HOME", "NVM_DIR", "NVM_BIN", "FNM_DIR", "FNM_MULTISHELL_PATH",
	"ASDF_DIR", "ASDF_DATA_DIR", "MISE_DATA_DIR", "RUSTUP_HOME", "CARGO_HOME", "GOROOT", "GOPATH", "GOMODCACHE",
	"JAVA_HOME", "PLAYWRIGHT_BROWSERS_PATH", "UV_CACHE_DIR", "UV_PYTHON_INSTALL_DIR", "PIP_CACHE_DIR", "USER", "LOGNAME",
}

// Parse reads a configuration and fills in defaults.
func Parse(data []byte) (*File, error) {
	var f File
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if len(f.Tasks) == 0 {
		return nil, fmt.Errorf("%s: no tasks", FileName)
	}
	if len(f.Scope) == 0 {
		f.Scope = []string{"**"}
	}
	if len(f.Mounts) == 0 {
		f.Mounts = []string{"node_modules"}
	}
	for _, m := range f.Mounts {
		if m == "" || strings.ContainsAny(m, "/*?[") {
			return nil, fmt.Errorf("%s: mount %q must be a plain directory name", FileName, m)
		}
	}
	switch f.Existence {
	case "":
		f.Existence = "ancestors"
	case "ancestors", "listed", "scope":
	default:
		return nil, fmt.Errorf("%s: existence must be \"ancestors\", \"listed\" or \"scope\"", FileName)
	}
	for _, name := range f.Toolchain {
		if name == "" || strings.ContainsAny(name, " \t\n/\\") {
			return nil, fmt.Errorf("%s: toolchain entry %q must be a program name such as \"node\"; dejamo hashes the program, it does not run a command", FileName, name)
		}
	}
	if f.Setup != nil {
		if strings.TrimSpace(f.Setup.Run) == "" {
			return nil, fmt.Errorf("%s: setup has no command", FileName)
		}
		if _, err := glob.Compile(f.Setup.Files); err != nil {
			return nil, fmt.Errorf("%s: setup.files: %w", FileName, err)
		}
		if f.Setup.Timeout != "" {
			if d, err := time.ParseDuration(f.Setup.Timeout); err != nil || d <= 0 {
				return nil, fmt.Errorf("%s: setup: bad timeout %q", FileName, f.Setup.Timeout)
			}
		}
	}
	switch f.Home {
	case "":
		f.Home = "empty"
	case "empty", "host":
	default:
		return nil, fmt.Errorf("%s: home must be \"empty\" or \"host\"", FileName)
	}
	if _, err := glob.Compile(f.Scope); err != nil {
		return nil, fmt.Errorf("%s: scope: %w", FileName, err)
	}
	if _, err := glob.Compile(f.Always); err != nil {
		return nil, fmt.Errorf("%s: always: %w", FileName, err)
	}
	for name, t := range f.Tasks {
		if t == nil || strings.TrimSpace(t.Run) == "" {
			return nil, fmt.Errorf("%s: task %q has no command", FileName, name)
		}
		if strings.ContainsAny(name, " \t\n[]/") {
			return nil, fmt.Errorf("%s: task name %q may not contain spaces, slashes or brackets", FileName, name)
		}
		t.Cwd = path.Clean(strings.TrimPrefix(filepath.ToSlash(t.Cwd), "./"))
		if t.Cwd == "." {
			t.Cwd = ""
		}
		if t.Cwd == ".." || strings.HasPrefix(t.Cwd, "../") || path.IsAbs(t.Cwd) {
			return nil, fmt.Errorf("%s: task %q: cwd must stay inside the repository", FileName, name)
		}
		if _, err := glob.Compile(t.Scope); err != nil {
			return nil, fmt.Errorf("%s: task %q: scope: %w", FileName, name, err)
		}
		if _, err := glob.Compile(t.Always); err != nil {
			return nil, fmt.Errorf("%s: task %q: always: %w", FileName, name, err)
		}
		if t.Timeout != "" {
			if d, err := time.ParseDuration(t.Timeout); err != nil || d <= 0 {
				return nil, fmt.Errorf("%s: task %q: bad timeout %q", FileName, name, t.Timeout)
			}
		}
		switch t.Inputs {
		case "", "observed":
			t.Inputs = ""
		case "scope":
		default:
			return nil, fmt.Errorf("%s: task %q: inputs must be \"observed\" or \"scope\"", FileName, name)
		}
		if t.Cpus < -1 {
			return nil, fmt.Errorf("%s: task %q: cpus must be a number of job slots, or -1 for all of them", FileName, name)
		}
		if t.Split == nil && strings.Contains(t.Run, "{files}") {
			return nil, fmt.Errorf("%s: task %q uses {files} without split", FileName, name)
		}
		if t.Split != nil {
			if len(t.Split.Files) == 0 {
				return nil, fmt.Errorf("%s: task %q: split needs files", FileName, name)
			}
			if _, err := glob.Compile(t.Split.Files); err != nil {
				return nil, fmt.Errorf("%s: task %q: split.files: %w", FileName, name, err)
			}
			switch t.Split.By {
			case "", "bucket":
				t.Split.By = "bucket"
				if t.Split.Buckets <= 0 {
					return nil, fmt.Errorf("%s: task %q: split needs buckets > 0 or by: \"file\"", FileName, name)
				}
			case "file":
				if t.Split.Buckets != 0 {
					return nil, fmt.Errorf("%s: task %q: split.buckets has no meaning with by: \"file\"", FileName, name)
				}
			case "dir":
				if t.Split.Buckets < 0 {
					return nil, fmt.Errorf("%s: task %q: split.buckets must not be negative", FileName, name)
				}
			default:
				return nil, fmt.Errorf("%s: task %q: split.by must be \"bucket\", \"file\" or \"dir\"", FileName, name)
			}
		}
		for _, n := range t.Needs {
			if _, ok := f.Tasks[n]; !ok {
				return nil, fmt.Errorf("%s: task %q needs unknown task %q", FileName, name, n)
			}
			if n == name {
				return nil, fmt.Errorf("%s: task %q needs itself", FileName, name)
			}
		}
	}
	if err := f.checkCycles(); err != nil {
		return nil, err
	}
	if err := f.Trust.Validate(); err != nil {
		return nil, fmt.Errorf("%s: trust: %w", FileName, err)
	}
	return &f, nil
}

func (f *File) checkCycles() error {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var visit func(string) error
	visit = func(n string) error {
		switch color[n] {
		case grey:
			return fmt.Errorf("%s: tasks need each other in a cycle through %q", FileName, n)
		case black:
			return nil
		}
		color[n] = grey
		for _, d := range f.Tasks[n].Needs {
			if err := visit(d); err != nil {
				return err
			}
		}
		color[n] = black
		return nil
	}
	for n := range f.Tasks {
		if err := visit(n); err != nil {
			return err
		}
	}
	return nil
}

// TaskNames returns the task names in sorted order.
func (f *File) TaskNames() []string {
	names := make([]string, 0, len(f.Tasks))
	for n := range f.Tasks {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Instance is one command a run may execute: a task, or one group of a
// split task.
type Instance struct {
	Name     string   // "test", "test[2/8]" or "test[src/a.test.ts]"
	Task     string   // the task it came from
	Run      string   // the final command line
	Cwd      string   // working directory relative to the repository root
	Files    []string // repository-relative files a split instance was given
	Scope    []string // scope patterns
	ScopeSet *glob.Set
	Always   []string // always patterns, defaults included
	Env      []string // keyed environment variable names, sorted
	Portable bool
	Network  bool
	Cpus     int
	Timeout  time.Duration
	Needs    []string // task names
	Inputs   string   // "" for observed reads, "scope" for the whole scope
}

// Select returns the tasks to run for the given names, with everything they
// need, in sorted order. No names selects every task.
func (f *File) Select(names []string) ([]string, error) {
	want := map[string]bool{}
	var add func(string)
	add = func(n string) {
		if want[n] {
			return
		}
		want[n] = true
		for _, d := range f.Tasks[n].Needs {
			add(d)
		}
	}
	if len(names) == 0 {
		for n := range f.Tasks {
			add(n)
		}
	}
	for _, n := range names {
		if _, ok := f.Tasks[n]; !ok {
			return nil, fmt.Errorf("unknown task %q (have: %s)", n, strings.Join(f.TaskNames(), ", "))
		}
		add(n)
	}
	out := make([]string, 0, len(want))
	for n := range want {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// Instances expands the named tasks against the snapshot's paths, which must
// be sorted.
func (f *File) Instances(tasks []string, paths []string) ([]Instance, error) {
	var out []Instance
	for _, name := range tasks {
		t := f.Tasks[name]
		scope := f.Scope
		if len(t.Scope) > 0 {
			scope = t.Scope
		}
		scopeSet, err := glob.Compile(scope)
		if err != nil {
			return nil, err
		}
		base := Instance{
			Name:     name,
			Task:     name,
			Run:      t.Run,
			Cwd:      t.Cwd,
			Scope:    scope,
			ScopeSet: scopeSet,
			Always:   concat(DefaultAlways, f.Always, t.Always),
			Env:      sortedUnique(concat(f.Env, t.Env)),
			Portable: t.Portable,
			Network:  t.Network,
			Cpus:     t.Cpus,
			Needs:    append([]string(nil), t.Needs...),
			Inputs:   t.Inputs,
		}
		if t.Timeout != "" {
			base.Timeout, _ = time.ParseDuration(t.Timeout)
		}
		if t.Split == nil {
			out = append(out, base)
			continue
		}
		fileSet, err := glob.Compile(t.Split.Files)
		if err != nil {
			return nil, err
		}
		var files []string
		for _, p := range paths {
			if fileSet.Match(p) && scopeSet.Match(p) {
				files = append(files, p)
			}
		}
		groups := map[string][]string{}
		var order []string
		dirs := map[string][]string{} // by "dir": label -> its directories, sorted
		switch t.Split.By {
		case "file":
			for _, p := range files {
				label := p
				groups[label] = []string{p}
				order = append(order, label)
			}
		case "dir":
			// The command gets directories, not the files in them: tools
			// such as go test and cargo test take packages. Without
			// buckets there is one instance per directory, in path order.
			// With them, a directory's group depends only on its path.
			n := t.Split.Buckets
			for _, p := range files {
				d := path.Dir(p)
				label := d
				if n > 0 {
					h := fnv.New32a()
					h.Write([]byte(d))
					label = fmt.Sprintf("%d/%d", int(h.Sum32()%uint32(n))+1, n)
				}
				if _, ok := groups[label]; !ok {
					order = append(order, label)
				}
				if !slices.Contains(dirs[label], d) {
					dirs[label] = append(dirs[label], d)
				}
				groups[label] = append(groups[label], p)
			}
			if n > 0 {
				sortBuckets(order)
			} else {
				sort.Strings(order)
			}
			for _, ds := range dirs {
				sort.Strings(ds)
			}
		default:
			n := t.Split.Buckets
			for _, p := range files {
				h := fnv.New32a()
				h.Write([]byte(p))
				label := fmt.Sprintf("%d/%d", int(h.Sum32()%uint32(n))+1, n)
				if _, ok := groups[label]; !ok {
					order = append(order, label)
				}
				groups[label] = append(groups[label], p)
			}
			sortBuckets(order)
		}
		for _, label := range order {
			inst := base
			inst.Name = name + "[" + label + "]"
			inst.Files = groups[label]
			targets := inst.Files
			if d, ok := dirs[label]; ok {
				targets = d
			}
			args := make([]string, len(targets))
			for i, p := range targets {
				rel := p
				if inst.Cwd != "" {
					r, err := filepath.Rel(filepath.FromSlash(inst.Cwd), filepath.FromSlash(p))
					if err != nil {
						return nil, err
					}
					rel = filepath.ToSlash(r)
				}
				switch {
				case t.Split.By == "dir" && rel == ".":
					rel = "."
				case t.Split.By == "dir":
					// ./pkg, never pkg: go test reads a bare name as an
					// import path.
					if !strings.HasPrefix(rel, "../") {
						rel = "./" + rel
					}
				case strings.HasPrefix(rel, "-"):
					rel = "./" + rel // never let a file name read as an option
				}
				args[i] = shellQuote(rel)
			}
			joined := strings.Join(args, " ")
			if strings.Contains(inst.Run, "{files}") {
				inst.Run = strings.ReplaceAll(inst.Run, "{files}", joined)
			} else {
				inst.Run = inst.Run + " " + joined
			}
			out = append(out, inst)
		}
	}
	return out, nil
}

// sortBuckets sorts bucket labels such as "2/8" by their number.
func sortBuckets(order []string) {
	sort.Slice(order, func(i, j int) bool {
		var a, b int
		fmt.Sscanf(order[i], "%d/", &a)
		fmt.Sscanf(order[j], "%d/", &b)
		return a < b
	})
}

func concat(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./-_", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ErrNoConfig is returned when the repository has no dejamo.json.
var ErrNoConfig = errors.New("no " + FileName + " at the repository root")
