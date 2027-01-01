// Package report turns a run into text for a terminal, a Markdown summary
// for a CI job page, and JSON for other programs.
package report

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/maskjelly/dejamo/internal/engine"
)

// Printer writes progress lines as tasks finish and a summary at the end.
//
// Much of what it prints comes from the repository being checked: file
// names, task names, what a command wrote. None of it may reach the terminal
// or a CI job log as anything but text. See Field, Lines and logLine.
type Printer struct {
	W       io.Writer
	Color   bool
	Verbose bool
	// GitHub says the output goes to a GitHub Actions job log, where a
	// line that starts with "::" is an instruction to the runner.
	GitHub bool

	mu    sync.Mutex
	width int
}

func (p *Printer) printf(format string, args ...any) {
	io.WriteString(p.W, Lines(fmt.Sprintf(format, args...), p.GitHub))
}

// Field makes a string from the repository safe to print inside a line.
// Everything that is not a visible character or a plain space is shown in
// escaped form: control characters and line breaks, and also the invisible
// characters that reorder or hide text. The string can then neither start a
// line of its own nor steer a terminal.
func Field(s string) string {
	for _, r := range s {
		if r != ' ' && !unicode.IsGraphic(r) || r == utf8.RuneError {
			q := strconv.QuoteToGraphic(s)
			return q[1 : len(q)-1]
		}
	}
	return s
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f }

// runnerSpace reports whether the GitHub Actions runner removes r from the
// start of a line before it looks for an instruction. The runner is a .NET
// program, and its notion of white space is wider than a blank or a tab.
func runnerSpace(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f }

// Lines makes text safe to write to a job log. On GitHub Actions a line that
// starts with "::" or "##[" is an instruction to the runner: it can set a
// step's outputs or hide text. Such a line gets a space after its first
// character and is then only text. Elsewhere the text is returned as it is.
func Lines(text string, github bool) string {
	if !github || !strings.Contains(text, "::") && !strings.Contains(text, "##[") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		t := strings.TrimLeftFunc(l, runnerSpace)
		if strings.HasPrefix(t, "::") || strings.HasPrefix(t, "##[") {
			lines[i] = l[:len(l)-len(t)] + t[:1] + " " + t[1:]
		}
	}
	return strings.Join(lines, "\n")
}

// logLine makes a line of a command's output safe to show on a terminal. It
// keeps colours and removes every other control sequence and character: a
// log can otherwise move the cursor, rewrite what is on screen or, on some
// terminals, put text on the clipboard.
func logLine(l string, colours bool) string {
	plain := true
	for i := 0; i < len(l); i++ {
		if c := l[i]; c < 0x20 && c != '\t' || c >= 0x7f {
			plain = false
			break
		}
	}
	if plain {
		return l
	}
	var b strings.Builder
	for i := 0; i < len(l); {
		if l[i] == 0x1b {
			j := i + 1
			switch {
			case j < len(l) && l[j] == '[':
				// A control sequence: parameters, then one final character.
				// The ones that end in m with only digits and semicolons
				// before it set colours.
				colour := true
				for j++; j < len(l) && l[j] >= 0x20 && l[j] <= 0x3f; j++ {
					if (l[j] < '0' || l[j] > '9') && l[j] != ';' {
						colour = false
					}
				}
				if j < len(l) && l[j] >= 0x40 && l[j] <= 0x7e {
					if colour && l[j] == 'm' && colours {
						b.WriteString(l[i : j+1])
					}
					j++
				}
			case j < len(l) && l[j] == ']':
				// An operating system command, up to a bell or ESC \.
				for j++; j < len(l) && l[j] != 0x07 && l[j] != 0x1b; j++ {
				}
				if j < len(l) && l[j] == 0x07 {
					j++
				} else if j+1 < len(l) && l[j+1] == '\\' {
					j += 2
				}
			case j < len(l) && l[j] >= 0x20 && l[j] < 0x7f:
				j++ // a two-character sequence
			}
			i = j
			continue
		}
		r, size := utf8.DecodeRuneInString(l[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError) // not text: some terminals act on such bytes
		case r == '\t' || !isControl(r):
			b.WriteString(l[i : i+size])
		}
		i += size
	}
	return b.String()
}

type style struct{ on bool }

func (s style) wrap(code, text string) string {
	if !s.on {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}
func (s style) green(t string) string { return s.wrap("32", t) }
func (s style) red(t string) string   { return s.wrap("31", t) }
func (s style) dim(t string) string   { return s.wrap("2", t) }
func (s style) bold(t string) string  { return s.wrap("1", t) }
func (s style) cyan(t string) string  { return s.wrap("36", t) }

// Event handles one progress event from the engine.
func (p *Printer) Event(ev engine.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := style{p.Color}
	switch ev.Kind {
	case "snapshot":
		r := ev.Report
		files := Count(r.Files, "file")
		if r.FreezeMs > 0 {
			files += " frozen in " + ms(r.FreezeMs)
		}
		parts := []string{"stage " + r.Stage, files}
		if r.Isolation != "" {
			parts = append(parts, "isolation "+r.Isolation)
		}
		if !r.PlanOnly && r.Tracker == "none" {
			parts = append(parts, "reads not tracked")
		}
		p.printf("%s\n", st.bold("dejamo")+st.dim(" · "+strings.Join(parts, " · ")))
	case "start":
		if p.Verbose {
			p.printf("  %s %s\n", st.dim("…"), Field(ev.Outcome.Name))
		}
	case "done":
		p.line(ev.Outcome, false)
	}
}

func (p *Printer) line(o *engine.Outcome, plan bool) {
	st := style{p.Color}
	name := Field(o.Name)
	why := Field(o.Why)
	if p.width > 0 && len(name) < p.width {
		name += strings.Repeat(" ", p.width-len(name))
	}
	switch o.Status {
	case engine.StatusHit:
		detail := "reused"
		if o.Saved > 0 {
			detail += ", saved " + dur(o.Saved)
		}
		if o.Signer != "" && p.Verbose {
			detail += " · " + Field(o.Tier) + " · " + Field(o.Signer)
		}
		p.printf("  %s %s  %s\n", st.green("✓"), name, st.dim(detail))
	case engine.StatusPassed:
		detail := "passed in " + dur(o.Duration)
		if o.Scope > 0 {
			detail += fmt.Sprintf(" · read %s of %s", commas(o.Read), Count(o.Scope, "file"))
		}
		if why != "" && p.Verbose {
			detail += " · ran because " + why
		}
		p.printf("  %s %s  %s\n", st.green("✓"), name, detail)
	case engine.StatusFailed:
		p.printf("  %s %s  %s\n", st.red("✗"), name, st.red(fmt.Sprintf("failed (exit %d) after %s", o.Exit, dur(o.Duration))))
	case engine.StatusMiss:
		p.printf("  %s %s  %s\n", st.cyan("○"), name, "would run"+st.dim(": "+why))
	case engine.StatusSkipped:
		p.printf("  %s %s  %s\n", st.dim("-"), name, st.dim("skipped: "+why))
	case engine.StatusOther:
		if p.Verbose || plan {
			p.printf("  %s %s  %s\n", st.dim("-"), name, st.dim(why))
		}
	case engine.StatusError:
		msg := "could not run"
		if o.Err != nil {
			msg += ": " + Field(o.Err.Error())
		}
		p.printf("  %s %s  %s\n", st.red("✗"), name, st.red(msg))
	}
}

// Prepare sets the column width from the task names of a finished plan.
func (p *Printer) Prepare(names []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range names {
		if len(n) > p.width {
			p.width = len(n)
		}
	}
	if p.width > 48 {
		p.width = 48
	}
}

// Plan prints every outcome of a plan-only run.
func (p *Printer) Plan(r *engine.Report) {
	names := make([]string, len(r.Outcomes))
	for i, o := range r.Outcomes {
		names[i] = o.Name
	}
	p.Prepare(names)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, o := range r.Outcomes {
		p.line(o, true)
	}
}

// Summary prints failures' logs and the closing line.
func (p *Printer) Summary(r *engine.Report) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := style{p.Color}
	for _, o := range failed(r) {
		p.printf("\n%s %s\n", st.red("──"), st.bold(Field(o.Name))+st.dim("  "+Field(o.LogPath)))
		// What a command wrote is shown as it is, so that it can be searched
		// for and copied. On GitHub Actions the runner is told to stop
		// taking instructions meanwhile. The word that makes it listen
		// again is made up now, after the command has ended: nothing in the
		// log can contain it.
		token := ""
		if p.GitHub {
			var raw [16]byte
			if _, err := rand.Read(raw[:]); err == nil {
				token = "dejamo-" + hex.EncodeToString(raw[:])
				fmt.Fprintf(p.W, "::stop-commands::%s\n", token)
			}
		}
		for _, l := range tail(o.LogPath, 60) {
			l = "  " + logLine(l, p.Color)
			if token == "" {
				l = Lines(l, p.GitHub)
			}
			fmt.Fprintln(p.W, l)
		}
		if token != "" {
			fmt.Fprintf(p.W, "::%s::\n", token)
		}
	}
	for _, w := range r.Warnings {
		p.printf("%s\n", st.dim("note: "+Field(w)))
	}
	if pk := r.Pack; pk != nil {
		what := "dependencies unpacked from the cache"
		if pk.Action == "created" {
			what = "dependencies packed for the cache"
		}
		p.printf("%s\n", st.dim(fmt.Sprintf("note: %s in %s (%d MB)", what, dur(pk.Took), (pk.Bytes+500_000)/1_000_000)))
	}
	if r.Kept != "" {
		p.printf("%s\n", st.dim("kept: "+Field(r.Kept)))
	}
	if p.Verbose && len(r.Tools) > 0 {
		parts := make([]string, len(r.Tools))
		for i, t := range r.Tools {
			id := t[1]
			if len(id) > 12 {
				id = id[:12]
			}
			parts[i] = Field(t[0]) + " " + id
		}
		p.printf("%s\n", st.dim("tools: "+strings.Join(parts, ", ")))
	}
	if p.Verbose && r.Policy != "" {
		p.printf("%s\n", st.dim("trust policy from "+Field(r.Policy)))
	}
	p.printf("%s\n", Headline(r))
}

// Headline is the one-line result of a run.
func Headline(r *engine.Report) string {
	c := r.Counts()
	total := len(r.Outcomes)
	var parts []string
	add := func(n int, label string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, label))
		}
	}
	add(c[engine.StatusHit], "reused")
	add(c[engine.StatusPassed], "passed")
	add(c[engine.StatusFailed], "failed")
	add(c[engine.StatusMiss], "would run")
	add(c[engine.StatusSkipped], "skipped")
	add(c[engine.StatusOther], "left to other shards")
	add(c[engine.StatusError], "could not run")
	var ran, saved time.Duration
	for _, o := range r.Outcomes {
		ran += o.Duration
		saved += o.Saved
	}
	if total == 0 {
		parts = []string{"nothing to do"}
	}
	s := fmt.Sprintf("%s: %s", Count(total, "task"), strings.Join(parts, ", "))
	if r.PlanOnly {
		if saved > 0 {
			s += fmt.Sprintf(" · %s of work already done", dur(saved))
		}
	} else {
		s += fmt.Sprintf(" · ran %s of work, reused %s", dur(ran), dur(saved))
	}
	s += " · " + dur(r.Wall) + " wall"
	return s
}

// mdEscaper puts a backslash before every character Markdown or HTML would
// take for markup.
var mdEscaper = strings.NewReplacer("\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "<", "&lt;", ">", "&gt;", "&", "&amp;", "|", "\\|", "~", "\\~", "#", "\\#", "!", "\\!")

// mdText makes a string from the repository plain text in Markdown.
func mdText(s string) string { return mdEscaper.Replace(Field(s)) }

// mdCode makes it the content of a code span in a table cell. Only the
// backquote that ends the span and the bar that ends the cell are markup
// there. Angle brackets are replaced all the same, at the price of showing
// as "&lt;": the text then stays inert even where a renderer disagrees
// about where the span ends.
func mdCode(s string) string {
	return strings.NewReplacer("`", "'", "|", "\\|", "<", "&lt;", ">", "&gt;", "&", "&amp;").Replace(Field(s))
}

// htmlText makes it text inside an HTML element.
func htmlText(s string) string { return html.EscapeString(Field(s)) }

// mdFence returns a code fence longer than any run of backquotes in text,
// so that nothing in the text can close the block.
func mdFence(text string) string {
	longest, run := 0, 0
	for i := 0; i < len(text); i++ {
		if text[i] == '`' {
			if run++; run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

// Markdown renders a run for a CI job summary.
func Markdown(r *engine.Report) string {
	var b strings.Builder
	c := r.Counts()
	var ran, saved time.Duration
	for _, o := range r.Outcomes {
		ran += o.Duration
		saved += o.Saved
	}
	verdict := "passed"
	if !r.OK() {
		verdict = "did not pass"
		if r.PlanOnly {
			verdict = "has work left"
		}
	}
	fmt.Fprintf(&b, "### dejamo: %s\n\n", verdict)
	fmt.Fprintf(&b, "%d of %d tasks reused an earlier result (%s of work). ", c[engine.StatusHit], len(r.Outcomes), dur(saved))
	if !r.PlanOnly {
		fmt.Fprintf(&b, "%d ran (%s of work). ", c[engine.StatusPassed]+c[engine.StatusFailed], dur(ran))
	}
	fmt.Fprintf(&b, "Stage `%s`, %s, %s wall.\n\n", r.Stage, Count(r.Files, "file"), dur(r.Wall))
	b.WriteString("| Task | Result | Time | Detail |\n|---|---|---|---|\n")
	outs := append([]*engine.Outcome(nil), r.Outcomes...)
	order := map[string]int{engine.StatusFailed: 0, engine.StatusError: 1, engine.StatusSkipped: 2, engine.StatusMiss: 3, engine.StatusPassed: 4, engine.StatusOther: 5, engine.StatusHit: 6}
	sort.SliceStable(outs, func(i, j int) bool { return order[outs[i].Status] < order[outs[j].Status] })
	shown := 0
	for _, o := range outs {
		if o.Status == engine.StatusHit && shown >= 60 {
			continue
		}
		shown++
		var result, t, detail string
		switch o.Status {
		case engine.StatusHit:
			result, t = "reused", "saved "+dur(o.Saved)
			detail = mdText(o.Signer)
		case engine.StatusPassed:
			result, t = "passed", dur(o.Duration)
			detail = fmt.Sprintf("read %s of %s", commas(o.Read), Count(o.Scope, "file"))
			if o.Why != "" {
				detail += "; ran because " + mdText(o.Why)
			}
		case engine.StatusFailed:
			result, t = "**failed**", dur(o.Duration)
			detail = fmt.Sprintf("exit %d", o.Exit)
		case engine.StatusMiss:
			result, detail = "would run", mdText(o.Why)
		case engine.StatusSkipped:
			result, detail = "skipped", mdText(o.Why)
		case engine.StatusOther:
			result, detail = "other shard", mdText(o.Why)
		case engine.StatusError:
			result = "**error**"
			if o.Err != nil {
				detail = mdText(o.Err.Error())
			}
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", mdCode(o.Name), result, t, detail)
	}
	if hidden := len(outs) - shown; hidden > 0 {
		fmt.Fprintf(&b, "\n%d more reused tasks are not listed.\n", hidden)
	}
	for _, o := range failed(r) {
		lines := tail(o.LogPath, 80)
		for i, l := range lines {
			lines[i] = logLine(l, false)
		}
		text := strings.Join(lines, "\n")
		fence := mdFence(text)
		fmt.Fprintf(&b, "\n<details><summary>Output of <code>%s</code> (last lines)</summary>\n\n%s\n%s\n%s\n\n</details>\n", htmlText(o.Name), fence, text, fence)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "\n> %s\n", mdText(w))
	}
	return b.String()
}

// TaskJSON is one task in the JSON report.
type TaskJSON struct {
	Name       string `json:"name"`
	Task       string `json:"task"`
	Run        string `json:"run"`
	Cwd        string `json:"cwd,omitempty"`
	Status     string `json:"status"`
	Key        string `json:"key"`
	Why        string `json:"why,omitempty"`
	Signer     string `json:"signer,omitempty"`
	Tier       string `json:"tier,omitempty"`
	DurationMs int64  `json:"durationMs"`
	SavedMs    int64  `json:"savedMs"`
	Exit       int    `json:"exit"`
	Read       int    `json:"read"`
	Scope      int    `json:"scope"`
	Log        string `json:"log,omitempty"`
	Error      string `json:"error,omitempty"`
	Record     string `json:"record,omitempty"`
	// Inputs is what a reused result depends on. Only explain fills it in.
	Inputs *InputsJSON `json:"inputs,omitempty"`
}

// InputsJSON lists what a result depends on.
type InputsJSON struct {
	Tracker string   `json:"tracker"` // "atime" when reads were observed, "none" when the whole scope counts
	Files   []string `json:"files"`   // files the run read
	Dirs    []string `json:"dirs"`    // directories whose set of entries counts; "." is the root
}

// SetupJSON is the dependency install in the JSON report.
type SetupJSON struct {
	Status     string `json:"status"` // "passed" when it ran here, "hit" when an earlier install was used, "failed", "error"
	ID         string `json:"id"`
	DurationMs int64  `json:"durationMs"`
	Exit       int    `json:"exit"`
	Log        string `json:"log,omitempty"`
	Error      string `json:"error,omitempty"`
}

// RunJSON is the JSON report of a run.
type RunJSON struct {
	OK         bool           `json:"ok"`
	Stage      string         `json:"stage"`
	Source     string         `json:"source"`
	Files      int            `json:"files"`
	Isolation  string         `json:"isolation,omitempty"`
	Deps       string         `json:"deps,omitempty"`
	Tracker    string         `json:"tracker,omitempty"`
	PlanOnly   bool           `json:"planOnly"`
	SnapshotMs int64          `json:"snapshotMs"`
	FreezeMs   int64          `json:"freezeMs"`
	LookupMs   int64          `json:"lookupMs"`
	SetupMs    int64          `json:"setupMs"`
	WallMs     int64          `json:"wallMs"`
	RanMs      int64          `json:"ranMs"`
	SavedMs    int64          `json:"savedMs"`
	Counts     map[string]int `json:"counts"`
	Setup      *SetupJSON     `json:"setup,omitempty"`
	Tasks      []TaskJSON     `json:"tasks"`
	Warnings   []string       `json:"warnings,omitempty"`
	Kept       string         `json:"kept,omitempty"`
	Pack       *PackJSON      `json:"pack,omitempty"`
	// Tools holds name and SHA-256 of the programs that are part of the
	// keys of this run.
	Tools [][2]string `json:"tools"`
	// Policy is where the trust policy came from when not from the work
	// tree: a commit id, or "origin/HEAD".
	Policy string `json:"policy,omitempty"`
}

// PackJSON says what happened to the packed dependency environment.
type PackJSON struct {
	Action string `json:"action"` // "restored" or "created"
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	Ms     int64  `json:"ms"`
}

// JSON renders a run for other programs.
func JSON(r *engine.Report) []byte { return renderJSON(r, false) }

// JSONWithInputs is JSON with, for every reused result, the files and
// directories it depends on.
func JSONWithInputs(r *engine.Report) []byte { return renderJSON(r, true) }

func renderJSON(r *engine.Report, inputs bool) []byte {
	out := RunJSON{
		OK: r.OK(), Stage: r.Stage, Source: r.Source, Files: r.Files, Isolation: r.Isolation, Deps: r.Deps, Tracker: r.Tracker,
		PlanOnly: r.PlanOnly, SnapshotMs: r.SnapshotMs, FreezeMs: r.FreezeMs, LookupMs: r.LookupMs, SetupMs: r.SetupMs, WallMs: r.Wall.Milliseconds(),
		Counts: r.Counts(), Warnings: r.Warnings, Tasks: []TaskJSON{}, Kept: r.Kept, Tools: r.Tools, Policy: r.Policy,
	}
	if out.Tools == nil {
		out.Tools = [][2]string{}
	}
	if pk := r.Pack; pk != nil {
		out.Pack = &PackJSON{Action: pk.Action, Path: pk.Path, Bytes: pk.Bytes, Ms: pk.Took.Milliseconds()}
	}
	if s := r.Setup; s != nil {
		out.Setup = &SetupJSON{Status: s.Status, ID: s.Key, DurationMs: s.Duration.Milliseconds(), Exit: s.Exit, Log: s.LogPath}
		if s.Err != nil {
			out.Setup.Error = s.Err.Error()
		}
	}
	for _, o := range r.Outcomes {
		t := TaskJSON{
			Name: o.Name, Task: o.Task, Run: o.Run, Cwd: o.Cwd, Status: o.Status, Key: o.Key, Why: o.Why, Signer: o.Signer, Tier: o.Tier,
			DurationMs: o.Duration.Milliseconds(), SavedMs: o.Saved.Milliseconds(), Exit: o.Exit, Read: o.Read, Scope: o.Scope, Log: o.LogPath,
		}
		if o.Err != nil {
			t.Error = o.Err.Error()
		}
		if o.Record != nil {
			t.Record = o.Record.ID()
			if inputs && o.Status == engine.StatusHit {
				m := o.Record.Manifest
				in := &InputsJSON{Tracker: m.Tracker, Files: make([]string, len(m.Files)), Dirs: make([]string, len(m.Dirs))}
				for i, f := range m.Files {
					in.Files[i] = f[0]
				}
				for i, d := range m.Dirs {
					in.Dirs[i] = d[0]
				}
				t.Inputs = in
			}
		}
		out.RanMs += t.DurationMs
		out.SavedMs += t.SavedMs
		out.Tasks = append(out.Tasks, t)
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return append(b, '\n')
}

// failed returns what failed and left a log: the setup command, on which
// every task waited, then tasks.
func failed(r *engine.Report) []*engine.Outcome {
	var out []*engine.Outcome
	if s := r.Setup; s != nil && s.Status == engine.StatusFailed && s.LogPath != "" {
		out = append(out, s)
	}
	for _, o := range r.Outcomes {
		if o.Status == engine.StatusFailed && o.LogPath != "" {
			out = append(out, o)
		}
	}
	return out
}

func tail(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if len(data) > 256<<10 {
		data = data[len(data)-256<<10:]
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = append([]string{fmt.Sprintf("… %d earlier lines in the log file", len(lines)-n)}, lines[len(lines)-n:]...)
	}
	return lines
}

func dur(d time.Duration) string {
	switch {
	case d <= 0:
		return "0s"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func ms(v int64) string { return dur(time.Duration(v) * time.Millisecond) }

// Count renders a number with its noun: "1 file", "2,300 files".
func Count(n int, noun string) string { return CountOf(n, noun, noun+"s") }

// CountOf is Count for a noun with an irregular plural.
func CountOf(n int, one, many string) string { return commas(n) + " " + plural(n, one, many) }

func commas(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return s
	}
	var out []byte
	for i, c := range []byte(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return string(out)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
