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
