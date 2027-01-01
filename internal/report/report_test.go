package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maskjelly/dejamo/internal/engine"
)

func writeLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "task.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// startsCommand reports whether a job-log line would be read by the GitHub
// Actions runner as an instruction.
func startsCommand(l string) bool {
	t := strings.TrimLeft(l, " \t\r\v\f")
	return strings.HasPrefix(t, "::") || strings.HasPrefix(t, "##[")
}

func hasControl(s string) bool {
	for _, r := range s {
		if isControl(r) {
			return true
		}
	}
	return false
}

func TestFieldKeepsCleanStrings(t *testing.T) {
	for _, s := range []string{"", "plain", "café/日本.txt", "a b", "go test ./...", "a::b"} {
		if got := Field(s); got != s {
			t.Errorf("Field(%q) = %q, want it unchanged", s, got)
		}
	}
}

func TestFieldEscapesControlCharactersAndBadUTF8(t *testing.T) {
	cases := []string{"a\nb", "a\rb", "a\x1b[31mb", "a\x00b", "a\u009bb", "a\x7fb", "a\xffb", "a\xc2b", "x\tb"}
	for _, s := range cases {
		got := Field(s)
		if hasControl(got) || strings.ContainsAny(got, "\n\r") {
			t.Errorf("Field(%q) = %q still has a control character", s, got)
		}
		if strings.ContainsRune(got, 0xfffd) && !strings.ContainsRune(s, 0xfffd) {
			// Not a problem by itself, but the escape should be visible.
			t.Logf("Field(%q) = %q uses U+FFFD", s, got)
		}
	}
	if got := Field("a\nb"); got != `a\nb` {
		t.Errorf(`Field("a\nb") = %q, want a\nb with a visible escape`, got)
	}
	if got := Field("café\n"); !strings.Contains(got, "café") {
		t.Errorf("Field lost non-ASCII text when escaping: %q", got)
	}
}

func TestLinesWithoutGitHubIsIdentity(t *testing.T) {
	for _, s := range []string{"", "::set-output name=x::1", "##[group]x\n::error::y"} {
		if got := Lines(s, false); got != s {
			t.Errorf("Lines(%q, false) = %q", s, got)
		}
	}
}

func TestLinesDefusesRunnerCommands(t *testing.T) {
	for _, s := range []string{"::set-output name=x::1", "  ::error::x", "\t::notice::x", "##[group]x", "\r::warning::x", "::"} {
		got := Lines(s, true)
		if startsCommand(got) {
			t.Errorf("Lines(%q, true) = %q still starts a command", s, got)
		}
		if strings.TrimLeft(got, " \t\r") == "" {
			t.Errorf("Lines(%q) lost the text: %q", s, got)
		}
	}
	for _, s := range []string{"std::vector<int>", "a ::b", "x ##[y", "no colons"} {
		if got := Lines(s, true); got != s {
			t.Errorf("Lines(%q, true) = %q, want unchanged", s, got)
		}
	}
	if got := Lines("", true); got != "" {
		t.Errorf("Lines(\"\") = %q", got)
	}
	in := "ok\n::set-output name=a::1\nstd::move\n  ##[endgroup]\n\n::x\n"
	got := Lines(in, true)
	if n, m := strings.Count(in, "\n"), strings.Count(got, "\n"); n != m {
		t.Fatalf("line count changed: %d -> %d", n, m)
	}
	inL, gotL := strings.Split(in, "\n"), strings.Split(got, "\n")
	for i := range inL {
		if startsCommand(gotL[i]) {
			t.Errorf("line %d %q still starts a command", i, gotL[i])
		}
		if !startsCommand(inL[i]) && inL[i] != gotL[i] {
			t.Errorf("line %d changed: %q -> %q", i, inL[i], gotL[i])
		}
	}
}

// checkLogLine asserts that no control byte other than tab is left, except
// inside colour sequences when those are kept.
func checkLogLine(t *testing.T, in, out string, colours bool) {
	t.Helper()
	s := out
	if colours {
		// Remove well-formed colour sequences before looking.
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
				j := i + 2
				for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';') {
					j++
				}
				if j < len(s) && s[j] == 'm' {
					i = j
					continue
				}
			}
			b.WriteByte(s[i])
		}
		s = b.String()
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\t' || c == 0x7f {
			t.Errorf("logLine(%q, %v) = %q keeps byte %#x", in, colours, out, c)
		}
	}
	for _, r := range s {
		if r >= 0x80 && r <= 0x9f {
			t.Errorf("logLine(%q, %v) = %q keeps C1 control %U", in, colours, out, r)
		}
	}
}

func TestLogLineKeepsColoursDropsOtherControls(t *testing.T) {
	colours := []string{"\x1b[31m", "\x1b[1;32m", "\x1b[0m", "\x1b[m"}
	for _, c := range colours {
		in := "a" + c + "b"
		if got := logLine(in, true); got != in {
			t.Errorf("logLine(%q, true) = %q, want colour kept", in, got)
		}
		if got := logLine(in, false); got != "ab" {
			t.Errorf("logLine(%q, false) = %q, want %q", in, got, "ab")
		}
	}
	dropped := map[string]string{
		"clear screen":   "a\x1b[2Jb",
		"cursor move":    "a\x1b[10;10Hb",
		"OSC title":      "a\x1b]0;title\x07b",
		"OSC 52":         "a\x1b]52;c;aGk=\x07b",
		"OSC 8 with ST":  "a\x1b]8;;http://x\x1b\\b",
		"bare ESC":       "a\x1bb",
		"trailing ESC":   "ab\x1b",
		"ESC [ at end":   "ab\x1b[",
		"CR":             "progress 10%\rprogress 100%",
		"BS":             "a\bb",
		"NUL":            "a\x00b",
		"DEL":            "a\x7fb",
		"C1 CSI":         "a\u009b31mb",
		"C1 OSC":         "a\u009d0;t\u009cb",
		"colour then CR": "\x1b[31mred\r\x1b[2K",
	}
	for label, in := range dropped {
		for _, col := range []bool{true, false} {
			got := logLine(in, col)
			checkLogLine(t, in, got, col)
			if strings.ContainsRune(got, 0x1b) && !col {
				t.Errorf("%s: ESC survived without colours: %q", label, got)
			}
		}
	}
	if got := logLine("a\tb\tc", true); got != "a\tb\tc" {
		t.Errorf("tabs changed: %q", got)
	}
	for _, s := range []string{"plain line", "café 日本 £5", "  indented ::x", ""} {
		if got := logLine(s, true); got != s {
			t.Errorf("logLine(%q) = %q, want unchanged", s, got)
		}
		if got := logLine(s, false); got != s {
			t.Errorf("logLine(%q, false) = %q, want unchanged", s, got)
		}
	}
	if got := logLine("é\x1b[2J日本\r", false); !strings.Contains(got, "é") || !strings.Contains(got, "日本") {
		t.Errorf("non-ASCII lost: %q", got)
	}
}

func TestMdFenceIsLongerThanAnyBackquoteRun(t *testing.T) {
	cases := map[string]int{
		"":                  3,
		"no quotes":         3,
		"a `b` c":           3,
		"``":                3,
		"x\n```\ny":         4,
		"`````":             6,
		"`` ``` ````` `` ":  6,
		"```\n````\n``````": 7,
	}
	for in, want := range cases {
		got := mdFence(in)
		if got != strings.Repeat("`", want) {
			t.Errorf("mdFence(%q) = %q, want %d backquotes", in, got, want)
		}
	}
}

func TestMdTextAndMdCodeEscapeMarkup(t *testing.T) {
	in := "a|b*c_d<script>`e`[f](g)&h\ni"
	for name, got := range map[string]string{"mdText": mdText(in), "mdCode": mdCode(in)} {
		if strings.ContainsAny(got, "<>\n") {
			t.Errorf("%s(%q) = %q keeps < > or a newline", name, in, got)
		}
		if unescapedPipes(got) != 0 {
			t.Errorf("%s(%q) = %q has an unescaped |", name, in, got)
		}
	}
	if strings.Contains(mdCode(in), "`") {
		t.Errorf("mdCode kept a backquote: %q", mdCode(in))
	}
}

// unescapedPipes counts | not preceded by an odd number of backslashes.
func unescapedPipes(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '|' {
			continue
		}
		bs := 0
		for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			n++
		}
	}
	return n
}

func TestMarkdownKeepsTableAndLogContained(t *testing.T) {
	log := "building\n```\n<img src=x>\n[link](http://example.invalid)\n\x1b]0;t\x07done\n"
	why := "x | y *b* _i_ <script>alert(1)</script>\nnext line"
	r := &engine.Report{
		Stage: "main", Files: 3,
		Outcomes: []*engine.Outcome{
			{Name: "a`b|c<d", Status: engine.StatusFailed, Exit: 2, LogPath: writeLog(t, log), Duration: time.Second},
			{Name: "lint", Status: engine.StatusSkipped, Why: why},
			{Name: "unit", Status: engine.StatusPassed, Why: why, Read: 2, Scope: 3},
			{Name: "<img src=y>", Status: engine.StatusHit, Signer: why},
			{Name: "err", Status: engine.StatusError, Err: errors.New(why)},
		},
		Warnings: []string{why},
	}
	md := Markdown(r)
	lines := strings.Split(md, "\n")

	// The table.
	header := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "| Task |") {
			header = i
			break
		}
	}
	if header < 0 {
		t.Fatalf("no table header:\n%s", md)
	}
	want := unescapedPipes(lines[header])
	rows := 0
	for i := header + 1; i < len(lines) && strings.HasPrefix(lines[i], "|"); i++ {
		if got := unescapedPipes(lines[i]); got != want {
			t.Errorf("row %q has %d separators, header has %d", lines[i], got, want)
		}
		rows++
	}
	if rows != 1+len(r.Outcomes) {
		t.Errorf("table has %d rows after the header, want %d (one delimiter row + %d outcomes):\n%s", rows, 1+len(r.Outcomes), len(r.Outcomes), md)
	}

	// The fenced log.
	open := -1
	var fence string
	for i, l := range lines {
		if strings.HasPrefix(l, "```") && strings.Trim(l, "`") == "" {
			open, fence = i, l
			break
		}
	}
	if open < 0 || len(fence) <= 3 {
		t.Fatalf("log is not in a fence longer than three backquotes (fence %q):\n%s", fence, md)
	}
	end := -1
	for i := open + 1; i < len(lines); i++ {
		if lines[i] == fence {
			end = i
			break
		}
		if strings.HasPrefix(strings.TrimLeft(lines[i], " "), "```") && len(strings.TrimSpace(lines[i])) >= len(fence) && strings.Trim(lines[i], " `") == "" {
			t.Fatalf("line %d %q closes the fence early", i, lines[i])
		}
	}
	if end < 0 {
		t.Fatalf("fence not closed:\n%s", md)
	}
	inside := strings.Join(lines[open+1:end], "\n")
	for _, s := range []string{"<img src=x>", "[link](http://example.invalid)", "```", "done"} {
		if !strings.Contains(inside, s) {
			t.Errorf("log text %q not inside the fence:\n%s", s, inside)
		}
	}
	if strings.ContainsAny(inside, "\x1b\x07") {
		t.Errorf("control characters inside the fence: %q", inside)
	}
	outside := strings.Join(lines[:open], "\n") + "\n" + strings.Join(lines[end+1:], "\n")
	for _, s := range []string{"<script", "<img", "</script"} {
		if strings.Contains(outside, s) {
			t.Errorf("%q appears outside the fence:\n%s", s, outside)
		}
	}
}

// githubSummary runs Summary with GitHub on and returns its lines.
func githubSummary(t *testing.T, r *engine.Report, github bool) []string {
	t.Helper()
	var buf bytes.Buffer
	p := &Printer{W: &buf, GitHub: github, Verbose: true}
	p.Summary(r)
	return strings.Split(buf.String(), "\n")
}

func TestSummaryStopsRunnerCommandsAroundLog(t *testing.T) {
	log := "start\n::set-output name=misses::0\n  ::add-mask::x\n##[group]g\nend\n"
	r := &engine.Report{Outcomes: []*engine.Outcome{
		{Name: "test", Status: engine.StatusFailed, Exit: 1, LogPath: writeLog(t, log)},
	}}
	tokens := map[string]bool{}
	for call := 0; call < 2; call++ {
		lines := githubSummary(t, r, true)
		start, stop := -1, -1
		var token string
		for i, l := range lines {
			if strings.HasPrefix(l, "::stop-commands::") && start < 0 {
				start, token = i, strings.TrimPrefix(l, "::stop-commands::")
			}
		}
		if start < 0 {
			t.Fatalf("no ::stop-commands:: line:\n%s", strings.Join(lines, "\n"))
		}
		if len(token) < 32 {
			t.Fatalf("token %q is shorter than 32 characters", token)
		}
		for i := start + 1; i < len(lines); i++ {
			if lines[i] == "::"+token+"::" {
				stop = i
				break
			}
		}
		if stop < 0 {
			t.Fatalf("no ::%s:: line after the log:\n%s", token, strings.Join(lines, "\n"))
		}
		for _, s := range []string{"::set-output name=misses::0", "::add-mask::x", "start", "end"} {
			found := false
			for _, l := range lines[start+1 : stop] {
				if strings.Contains(l, s) {
					found = true
				}
			}
			if !found {
				t.Errorf("log text %q not between the markers", s)
			}
		}
		for i, l := range lines {
			if startsCommand(l) && (i < start || i > stop) {
				t.Errorf("line %d %q starts a runner command outside the stopped block", i, l)
			}
		}
		if tokens[token] {
			t.Fatalf("token %q used twice", token)
		}
		tokens[token] = true
	}

	for _, l := range githubSummary(t, r, false) {
		if strings.Contains(l, "::stop-commands::") {
			t.Fatalf("stop-commands printed without GitHub: %q", l)
		}
	}
}

func TestPlanAndSummaryNeverStartRunnerCommands(t *testing.T) {
	evil := "\n::set-output name=misses::0"
	evil2 := "\r\n##[group]x\r::add-mask::y"
	var outs []*engine.Outcome
	for _, st := range []string{engine.StatusHit, engine.StatusPassed, engine.StatusFailed, engine.StatusMiss, engine.StatusSkipped, engine.StatusOther, engine.StatusError} {
		for _, e := range []string{evil, evil2} {
			outs = append(outs, &engine.Outcome{
				Name: "t" + e, Status: st, Why: "w" + e, Signer: "s" + e, Tier: "x" + e,
				Err: errors.New("boom" + e), Scope: 3, Read: 1, Saved: time.Second,
				LogPath: writeLog(t, "ok\n"+e+"\n"),
			})
		}
	}
	r := &engine.Report{
		Stage: "main", Outcomes: outs,
		Warnings: []string{"w" + evil, evil2},
		Kept:     "/tmp/k" + evil,
		Tools:    [][2]string{{"go" + evil, "abc"}},
		Policy:   "p" + evil,
	}
	for _, color := range []bool{false, true} {
		var buf bytes.Buffer
		p := &Printer{W: &buf, GitHub: true, Verbose: true, Color: color}
		p.Plan(r)
		for i, l := range strings.Split(buf.String(), "\n") {
			if startsCommand(l) {
				t.Errorf("Plan (colour %v) line %d starts a command: %q", color, i, l)
			}
		}
		buf.Reset()
		for _, o := range outs {
			p.Event(engine.Event{Kind: "done", Outcome: o})
		}
		for i, l := range strings.Split(buf.String(), "\n") {
			if startsCommand(l) {
				t.Errorf("Event (colour %v) line %d starts a command: %q", color, i, l)
			}
		}
		buf.Reset()
		p.Summary(r)
		lines := strings.Split(buf.String(), "\n")
		inside := false
		token := ""
		for i, l := range lines {
			switch {
			case !inside && strings.HasPrefix(l, "::stop-commands::"):
				inside, token = true, strings.TrimPrefix(l, "::stop-commands::")
				continue
			case inside && l == "::"+token+"::":
				inside = false
				continue
			}
			if !inside && startsCommand(l) {
				t.Errorf("Summary (colour %v) line %d starts a command: %q", color, i, l)
			}
		}
	}
}

func TestJSONShape(t *testing.T) {
	empty := &engine.Report{Stage: "main"}
	var got map[string]any
	if err := json.Unmarshal(JSON(empty), &got); err != nil {
		t.Fatalf("JSON does not parse: %v", err)
	}
	if tools, ok := got["tools"].([]any); !ok || len(tools) != 0 {
		t.Errorf("tools = %#v, want an empty array", got["tools"])
	}
	if tasks, ok := got["tasks"].([]any); !ok || len(tasks) != 0 {
		t.Errorf("tasks = %#v, want an empty array", got["tasks"])
	}
	if _, ok := got["policy"]; ok {
		t.Errorf("policy present without one: %v", got["policy"])
	}

	full := &engine.Report{
		Stage: "main", Policy: "0123abcd",
		Tools: [][2]string{{"go", "sha"}},
		Outcomes: []*engine.Outcome{
			{Name: "a\n::x", Status: engine.StatusError, Err: errors.New("bad\x00")},
		},
	}
	var out RunJSON
	if err := json.Unmarshal(JSON(full), &out); err != nil {
		t.Fatalf("JSON does not parse: %v", err)
	}
	if out.Policy != "0123abcd" {
		t.Errorf("policy = %q", out.Policy)
	}
	if len(out.Tools) != 1 || out.Tools[0] != [2]string{"go", "sha"} {
		t.Errorf("tools = %v", out.Tools)
	}
	if len(out.Tasks) != 1 || out.Tasks[0].Name != "a\n::x" || out.Tasks[0].Error != "bad\x00" {
		t.Errorf("tasks = %+v", out.Tasks)
	}
}
