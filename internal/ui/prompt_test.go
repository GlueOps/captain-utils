package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

// drain runs a command and feeds every message it produces back to the model.
func drain(m tea.Model, cmd tea.Cmd) tea.Model {
	if cmd == nil {
		return m
	}
	// blink and other timer commands never return in a test: skip what takes over 200ms
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-ch:
	case <-time.After(200 * time.Millisecond):
		return m
	}
	if b, ok := msg.(tea.BatchMsg); ok {
		for _, c := range b {
			m = drain(m, c)
		}
		return m
	}
	if msg == nil {
		return m
	}
	m, next := m.Update(msg)
	return drain(m, next)
}

func send(m tea.Model, msgs ...tea.Msg) tea.Model {
	for _, msg := range msgs {
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		m = drain(m, cmd)
	}
	return m
}

func typed(s string) []tea.Msg {
	var out []tea.Msg
	for _, r := range s {
		out = append(out, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	return out
}

// Tab completes the suggestion in the custom path prompt (read -e did); it must not submit.
func TestPathInputTabCompletesSuggestion(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	v := root + "/"
	var m tea.Model = newForm(pathInput("path>", &v))
	m = drain(m, m.Init())
	m = send(m, typed("al")...)
	m = send(m, tea.KeyMsg{Type: tea.KeyTab})
	if want := root + "/alpha/"; v != want {
		t.Fatalf("after al+Tab the text is %q, want %q", v, want)
	}
	m = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	_ = m
	if got, want := CleanPath(v), root+"/alpha"; got != want {
		t.Fatalf("submitted %q, want %q", got, want)
	}
}

func pagerView(t *testing.T, content string, w, h int) pager {
	t.Helper()
	m := send(newPager(content), tea.WindowSizeMsg{Width: w, Height: h})
	return m.(pager)
}

// A line longer than the terminal is fully visible (wrapped), not cut at the width.
func TestPagerWrapsLongLines(t *testing.T) {
	long := "image: sha256:" + strings.Repeat("abcdef0123456789", 27) // 14+432 chars, no spaces
	words := strings.Repeat("annotation value ", 25)
	p := pagerView(t, "first\n"+long+"\n"+words+"\nlast", 60, 40)
	view := ansi.Strip(p.View())
	for _, l := range strings.Split(view, "\n") {
		if ansi.StringWidth(l) > 60 {
			t.Fatalf("row wider than the terminal: %q", l)
		}
	}
	var sb strings.Builder
	for _, l := range strings.Split(view, "\n")[:len(p.rows)] {
		sb.WriteString(strings.TrimSpace(l[min(len(l), 2):]))
	}
	joined := strings.NewReplacer(" ", "").Replace(sb.String())
	if !strings.Contains(joined, strings.ReplaceAll(long, " ", "")) {
		t.Fatalf("the long line is not fully shown:\n%s", view)
	}
	if !strings.Contains(view, "4 last") {
		t.Fatalf("line numbers missing:\n%s", view)
	}
}

func TestPagerSearch(t *testing.T) {
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, "line")
	}
	lines[70] = "the NEEDLE is here"
	p := pagerView(t, strings.Join(lines, "\n"), 80, 10)
	var m tea.Model = p
	m = send(m, typed("/")...)
	m = send(m, typed("needle")...)
	m = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "NEEDLE") || !strings.Contains(view, "match 1/1") {
		t.Fatalf("search did not jump to the match:\n%s", view)
	}
	m = send(m, typed("/")...)
	m = send(m, typed("absent")...)
	m = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	if !strings.Contains(m.View(), "no match") {
		t.Fatalf("missing no-match status:\n%s", m.View())
	}
}

// A coloured line wider than the terminal stays coloured on its wrapped rows (regression: the
// gutter's reset left the tail of a red line uncoloured, so a digest or annotation value read as
// unchanged context).
func TestPagerKeepsColourOnWrappedRows(t *testing.T) {
	red := "\x1b[31m-image:" + strings.Repeat("abcdef0123", 15) + "\x1b[0m" // 157 columns, no word break
	p := pagerView(t, "ctx\n"+red+"\nctx", 100, 20)
	if len(p.rows) != 4 {
		t.Fatalf("rows %d, want 1 + 2 + 1:\n%s", len(p.rows), strings.Join(p.rows, "\n"))
	}
	for _, r := range p.rows[1:3] {
		text := r[strings.Index(r, "\x1b[0m ")+len("\x1b[0m "):]
		if !strings.HasPrefix(text, "\x1b[31m") {
			t.Fatalf("row not red after the gutter: %q", r)
		}
	}
	if !strings.HasSuffix(p.rows[1], "\x1b[0m") {
		t.Fatalf("the colour runs into the next row's gutter: %q", p.rows[1])
	}
	if strings.Contains(p.rows[0], "\x1b[31m") || strings.Contains(p.rows[3], "\x1b[31m") {
		t.Fatalf("colour leaked onto an uncoloured line:\n%s", strings.Join(p.rows, "\n"))
	}
}

// A search matches the unwrapped line: text that straddles a wrap point is found, and the view
// jumps to the line's first row (regression: "no match" at some terminal widths).
func TestPagerSearchMatchesAcrossAWrapPoint(t *testing.T) {
	// 40 columns, 42 lines = gutter 2 + space + 37 text columns: the wrap lands inside "some-image-name@sha256"
	line := strings.Repeat("x", 30) + "some-image-name@sha256:" + strings.Repeat("0", 40)
	filler := strings.Repeat("filler\n", 20) // enough rows around the line for the viewport to scroll to it
	p := pagerView(t, filler+line+"\n"+filler+"end", 40, 10)
	if p.first[20]+1 == p.first[21] {
		t.Fatalf("the long line did not wrap; the test needs it to")
	}
	var m tea.Model = p
	m = send(m, typed("/")...)
	m = send(m, typed("some-image-name@sha256")...)
	m = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	pg := m.(pager)
	if len(pg.matches) != 1 || pg.matches[0] != 20 || pg.vp.YOffset != pg.first[20] {
		t.Fatalf("matches %v at row %d, want line 20 at row %d", pg.matches, pg.vp.YOffset, pg.first[20])
	}
	if !strings.Contains(ansi.Strip(m.View()), "match 1/1") {
		t.Fatalf("status:\n%s", m.View())
	}
}

// Literal tabs are expanded before wrapping, so no row is wider than measured (a wider row made
// PgDn skip a row).
func TestPagerExpandsTabs(t *testing.T) {
	p := pagerView(t, strings.Repeat("\tcol", 30)+"\nnext", 40, 10)
	for _, r := range p.rows {
		if strings.Contains(r, "\t") || ansi.StringWidth(r) > 40 {
			t.Fatalf("row %q", r)
		}
	}
}

// A resize re-wraps the content but keeps the same line on top and the current match.
func TestPagerResizeKeepsTheLineAndTheMatch(t *testing.T) {
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, strings.Repeat("word ", 30))
	}
	lines[40], lines[60] = "NEEDLE one", "NEEDLE two"
	var m tea.Model = pagerView(t, strings.Join(lines, "\n"), 80, 10)
	m = send(m, typed("/")...)
	m = send(m, typed("needle")...)
	m = send(m, tea.KeyMsg{Type: tea.KeyEnter})
	m = send(m, typed("n")...)
	if pg := m.(pager); pg.at != 1 || pg.lineAt(pg.vp.YOffset) != 60 {
		t.Fatalf("before the resize: match %d on line %d", pg.at, pg.lineAt(pg.vp.YOffset))
	}
	m = send(m, tea.WindowSizeMsg{Width: 40, Height: 10})
	pg := m.(pager)
	if pg.at != 1 || pg.lineAt(pg.vp.YOffset) != 60 || pg.vp.YOffset != pg.first[60] {
		t.Fatalf("after the resize: match %d on line %d (row %d, want %d)", pg.at, pg.lineAt(pg.vp.YOffset), pg.vp.YOffset, pg.first[60])
	}
	if !strings.Contains(ansi.Strip(m.View()), "match 2/2") {
		t.Fatalf("status:\n%s", m.View())
	}
}

// Several candidates complete to their common prefix first, as read -e did; the candidates
// themselves are offered once nothing more is shared.
func TestPathSuggestionsCompleteTheCommonPrefixFirst(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"alpha", "alpine", "beta"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for typed, want := range map[string]string{
		"/a":   root + "/alp",
		"/alp": root + "/alpha/," + root + "/alpine/",
		"/b":   root + "/beta/",
		"/":    root + "/alpha/," + root + "/alpine/," + root + "/beta/",
	} {
		if got := strings.Join(PathSuggestions(root+typed), ","); got != want {
			t.Errorf("%q: got %q, want %q", typed, got, want)
		}
	}
}

// Ctrl-C in the pager means "abort the step", not "done reading": the model records it so Pager can
// return ErrInterrupted and no confirm follows. q and Esc only close the pager.
func TestPagerCtrlCAbortsWhereQOnlyCloses(t *testing.T) {
	for _, c := range []struct {
		key  tea.KeyMsg
		want bool
	}{
		{tea.KeyMsg{Type: tea.KeyCtrlC}, true},
		{tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}, false},
		{tea.KeyMsg{Type: tea.KeyEsc}, false},
	} {
		m, cmd := pagerView(t, "a\nb", 40, 10).Update(c.key)
		if cmd == nil {
			t.Fatalf("%s: the pager did not quit", c.key)
		}
		if got := m.(pager).interrupted; got != c.want {
			t.Fatalf("%s: interrupted %v, want %v", c.key, got, c.want)
		}
	}
}
