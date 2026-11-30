package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// ErrNoTerminal is returned by a prompt that has no terminal to ask on.
var ErrNoTerminal = errors.New("no terminal to ask on")

// ErrUsage marks a command line the flows cannot act on (a version that must be given
// without a terminal, say). The CLI exits 2 for it, like any other usage error.
var ErrUsage = errors.New("usage error")

type usageError struct{ err error }

func (u usageError) Error() string        { return u.err.Error() }
func (u usageError) Unwrap() error        { return u.err }
func (u usageError) Is(target error) bool { return target == ErrUsage }

// Usage marks err as a usage error (errors.Is(err, ErrUsage)) without changing its text.
func Usage(err error) error { return usageError{err} }

// ErrDeclined is returned by a flow whose confirmation was answered no. The CLI exits 3 for
// it, so "applied" and "skipped" differ for a script; the menu treats it as skipped.
var ErrDeclined = errors.New("declined")

// Back is what Choose returns when the operator backs out (Esc / Ctrl-C), and
// the option the menus offer for it.
const Back = "Back"

// Prompter asks the operator. Every method backs out cleanly: Esc or Ctrl-C in
// Choose returns Back, in Confirm returns false, in Path returns "".
type Prompter interface {
	Choose(title string, options ...string) (string, error)
	Confirm(title string) (bool, error)
	Input(title, placeholder string) (string, error)
	// Path asks for a directory with Tab completion, starting from prefill.
	// It returns the cleaned absolute path, or "" when left empty.
	Path(title, prefill string) (string, error)
	// Pager shows content scrollably; without a terminal it prints it.
	Pager(content string) error
	Interactive() bool
}

// TTY prompts on the terminal (huh forms, a bubbles viewport pager).
type TTY struct {
	In  *os.File
	Out io.Writer
}

// NewTTY returns a terminal prompter on stdin/stderr.
func NewTTY() *TTY { return &TTY{In: os.Stdin, Out: os.Stderr} }

// Interactive reports whether stdin is a terminal.
func (t *TTY) Interactive() bool { return term.IsTerminal(int(t.In.Fd())) }

func (t *TTY) run(f huh.Field) error {
	if !t.Interactive() {
		return ErrNoTerminal
	}
	// gum choose/confirm/input backed out on Esc as well as Ctrl-C; huh's default is Ctrl-C only
	return newForm(f).WithInput(t.In).WithOutput(t.Out).WithShowHelp(false).Run()
}

// newForm is a one-field form with the prompter's key bindings: Esc backs out as well as Ctrl-C
// (as gum did), and Tab completes a path suggestion (read -e did) instead of moving on, so only
// Enter submits an input.
func newForm(f huh.Field) *huh.Form {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(key.WithKeys("ctrl+c", "esc"))
	km.Input.AcceptSuggestion = key.NewBinding(key.WithKeys("tab", "ctrl+e"), key.WithHelp("tab", "complete"))
	km.Input.Next = key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "next"))
	return huh.NewForm(huh.NewGroup(f)).WithKeyMap(km)
}

// Choose shows a selection list.
func (t *TTY) Choose(title string, options ...string) (string, error) {
	var v string
	opts := make([]huh.Option[string], len(options))
	for i, o := range options {
		opts[i] = huh.NewOption(o, o)
	}
	err := t.run(huh.NewSelect[string]().Title(title).Options(opts...).Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return Back, nil
	}
	return v, err
}

// Confirm asks yes/no; No is the default.
func (t *TTY) Confirm(title string) (bool, error) {
	var v bool
	err := t.run(huh.NewConfirm().Title(title).Affirmative("Yes").Negative("No").Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return false, nil
	}
	return v, err
}

// Input asks for one line.
func (t *TTY) Input(title, placeholder string) (string, error) {
	var v string
	err := t.run(huh.NewInput().Title(title).Placeholder(placeholder).Value(&v))
	if errors.Is(err, huh.ErrUserAborted) {
		return "", nil
	}
	return strings.TrimSpace(v), err
}

// Path asks for a directory, completing entries on Tab.
func (t *TTY) Path(title, prefill string) (string, error) {
	v := prefill
	err := t.run(pathInput(title, &v))
	if errors.Is(err, huh.ErrUserAborted) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return CleanPath(v), nil
}

// pathInput is the Path prompt's field: v holds the text, Tab completes it.
func pathInput(title string, v *string) *huh.Input {
	in := huh.NewInput().Title(title).Value(v)
	in.SuggestionsFunc(func() []string { return PathSuggestions(*v) }, v)
	return in
}

// PathSuggestions completes the last element of a typed path to the
// directories next to it.
func PathSuggestions(typed string) []string {
	expanded := expandHome(typed)
	dir, prefix := filepath.Split(expanded)
	if dir == "" {
		dir = "."
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || (strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(prefix, ".")) {
			continue
		}
		// suggestions must extend what was typed, so keep its spelling (~ included)
		out = append(out, typed[:len(typed)-len(prefix)]+e.Name()+"/")
	}
	sort.Strings(out)
	return out
}

func expandHome(p string) string {
	home, _ := os.UserHomeDir()
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return home + p[1:]
	}
	return p
}

// CleanPath is ask_dir's normalisation: ~ expanded, a trailing / dropped, a
// relative path made absolute, symlinks resolved when the path exists.
func CleanPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = expandHome(p)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// Pager shows content in a scrollable viewport (q, Esc or Ctrl-C to leave); long lines wrap,
// lines are numbered and / searches (n and N for the next and previous match). Without a
// terminal it prints content as is.
func (t *TTY) Pager(content string) error {
	if !t.Interactive() || !IsTerminal(t.Out) {
		_, err := io.WriteString(t.Out, content)
		return err
	}
	_, err := tea.NewProgram(newPager(content), tea.WithInput(t.In), tea.WithOutput(t.Out), tea.WithAltScreen()).Run()
	return err
}

// pager is the diff pager: gum pager's soft wrap, line numbers and / search. The content is
// wrapped to the terminal width (ANSI colour is kept), so no part of a changed line is cut off.
type pager struct {
	lines   []string // content, one entry per source line
	vp      viewport.Model
	rows    []string // the wrapped, numbered rows the viewport shows
	plain   []string // rows without ANSI codes, what a search matches
	width   int
	ready   bool
	typing  bool // the search prompt is open
	search  textinput.Model
	query   string
	matches []int // row indexes
	at      int   // index into matches
}

func newPager(content string) pager {
	ti := textinput.New()
	ti.Prompt = "/"
	ti.CharLimit = 200
	return pager{lines: strings.Split(strings.TrimSuffix(content, "\n"), "\n"), search: ti}
}

// layout wraps every line to width and prefixes it with its number (blank on continuation rows).
func (p *pager) layout(width int) {
	gutter := len(fmt.Sprint(len(p.lines)))
	textW := width - gutter - 1
	if textW < 10 {
		textW = 10
	}
	p.rows, p.plain = p.rows[:0], p.plain[:0]
	for n, l := range p.lines {
		wrapped := strings.Split(ansi.Wrap(strings.TrimRight(l, "\r"), textW, ""), "\n")
		for k, w := range wrapped {
			num := strings.Repeat(" ", gutter)
			if k == 0 {
				num = fmt.Sprintf("%*d", gutter, n+1)
			}
			p.rows = append(p.rows, "\x1b[2m"+num+"\x1b[0m "+w)
			p.plain = append(p.plain, ansi.Strip(w))
		}
	}
	p.width = width
	p.vp.SetContent(strings.Join(p.rows, "\n"))
	p.find(p.query, false)
}

// find lists the rows containing q (case-insensitive); jump moves to the first one at or below the top.
func (p *pager) find(q string, jump bool) {
	p.query, p.matches, p.at = q, nil, 0
	if q == "" {
		return
	}
	lq := strings.ToLower(q)
	for i, r := range p.plain {
		if strings.Contains(strings.ToLower(r), lq) {
			p.matches = append(p.matches, i)
		}
	}
	if jump && len(p.matches) > 0 {
		for k, m := range p.matches {
			if m >= p.vp.YOffset {
				p.at = k
				break
			}
		}
		p.vp.SetYOffset(p.matches[p.at])
	}
}

func (p *pager) step(delta int) {
	if len(p.matches) == 0 {
		return
	}
	p.at = (p.at + delta + len(p.matches)) % len(p.matches)
	p.vp.SetYOffset(p.matches[p.at])
}

func (p pager) Init() tea.Cmd { return nil }

func (p pager) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		if !p.ready {
			p.vp = viewport.New(m.Width, m.Height-1)
			p.ready = true
		} else {
			p.vp.Width, p.vp.Height = m.Width, m.Height-1
		}
		p.layout(m.Width)
		return p, nil
	case tea.KeyMsg:
		if p.typing {
			switch m.String() {
			case "enter":
				p.typing = false
				p.search.Blur()
				p.find(p.search.Value(), true)
				return p, nil
			case "esc", "ctrl+c":
				p.typing = false
				p.search.Blur()
				return p, nil
			}
			var cmd tea.Cmd
			p.search, cmd = p.search.Update(msg)
			return p, cmd
		}
		switch m.String() {
		case "q", "esc", "ctrl+c":
			return p, tea.Quit
		case "/":
			p.typing = true
			p.search.SetValue("")
			return p, p.search.Focus()
		case "n":
			p.step(1)
			return p, nil
		case "N":
			p.step(-1)
			return p, nil
		case "g", "home":
			p.vp.GotoTop()
			return p, nil
		case "G", "end":
			p.vp.GotoBottom()
			return p, nil
		}
	}
	var cmd tea.Cmd
	p.vp, cmd = p.vp.Update(msg)
	return p, cmd
}

func (p pager) View() string {
	if !p.ready {
		return ""
	}
	status := fmt.Sprintf(" %3.f%%  ↑/↓ PgUp/PgDn scroll, / search, n/N next/previous match, q quits", p.vp.ScrollPercent()*100)
	switch {
	case p.typing:
		status = p.search.View()
	case p.query != "" && len(p.matches) == 0:
		status = fmt.Sprintf(" no match for %q (/ searches again, q quits)", p.query)
	case p.query != "":
		status = fmt.Sprintf(" match %d/%d for %q  n/N next/previous, / searches again, q quits", p.at+1, len(p.matches), p.query)
	}
	return p.vp.View() + "\n" + ansi.Truncate(status, p.width, "")
}

// Script is a Prompter for tests: it answers from a queue and records each question.
type Script struct {
	Answers []string // Choose: the option; Confirm: "yes"/"no"; Input/Path: the text
	Asked   []string
	Paged   []string
}

func (s *Script) next(q string) (string, error) {
	s.Asked = append(s.Asked, q)
	if len(s.Answers) == 0 {
		return "", fmt.Errorf("script: no answer for %q", q)
	}
	a := s.Answers[0]
	s.Answers = s.Answers[1:]
	return a, nil
}

// Choose answers from the script; the answer must be one of options.
func (s *Script) Choose(title string, options ...string) (string, error) {
	a, err := s.next("CHOOSE " + title + " [" + strings.Join(options, "|") + "]")
	if err != nil {
		return "", err
	}
	for _, o := range options {
		if o == a {
			return a, nil
		}
	}
	return "", fmt.Errorf("script: %q is not an option of %v", a, options)
}

// Confirm answers from the script.
func (s *Script) Confirm(title string) (bool, error) {
	a, err := s.next("CONFIRM " + title)
	return a == "yes", err
}

// Input answers from the script.
func (s *Script) Input(title, _ string) (string, error) { return s.next("INPUT " + title) }

// Path answers from the script, cleaned like the terminal prompt.
func (s *Script) Path(title, _ string) (string, error) {
	a, err := s.next("PATH " + title)
	return CleanPath(a), err
}

// Pager records the content.
func (s *Script) Pager(content string) error {
	s.Paged = append(s.Paged, content)
	return nil
}

// Interactive is always true for a script.
func (s *Script) Interactive() bool { return true }
