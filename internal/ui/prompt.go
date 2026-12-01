package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// ErrInterrupted is returned by the pager when the operator presses Ctrl-C in it (or the process
// gets SIGINT while it is open). The terminal is in raw mode then, so no signal cancels the
// command's context: the CLI maps this error to exit 130 as it does a cancelled context, and the
// flow stops without asking anything more. q and Esc, by contrast, mean "done reading".
var ErrInterrupted = errors.New("interrupted")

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
	form := newForm(f).WithInput(t.In).WithOutput(t.Out).WithShowHelp(false)
	err := form.Run()
	// A SIGTERM (or SIGINT sent by kill) ends the form through bubbletea's quit message with no
	// error and no answer, and a Select has already written the highlighted option into its
	// value: that is not an answer, so report it as backed out, never as the highlighted option.
	if err == nil && form.State != huh.StateCompleted {
		return huh.ErrUserAborted
	}
	return err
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

// PathSuggestions completes the last element of a typed path to the directories next to it.
// Like read -e, several candidates complete to what they share first (alpha/ and alpine/ give
// alp); the candidates themselves are offered once nothing more is shared.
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
	var names []string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || (strings.HasPrefix(e.Name(), ".") && !strings.HasPrefix(prefix, ".")) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	// suggestions must extend what was typed, so keep its spelling (~ included). A bare ~ expands
	// to a path whose last element is longer than what was typed: offer ~/ and nothing else.
	if len(prefix) > len(typed) {
		if typed == "~" {
			return []string{"~/"}
		}
		return nil
	}
	base := typed[:len(typed)-len(prefix)]
	if len(names) > 1 {
		if common := commonPrefix(names); len(common) > len(prefix) {
			return []string{base + common}
		}
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = base + n + "/"
	}
	return out
}

// commonPrefix is the longest prefix every name shares, cut on a rune boundary.
func commonPrefix(names []string) string {
	common := []rune(names[0])
	for _, n := range names[1:] {
		r := []rune(n)
		i := 0
		for i < len(common) && i < len(r) && common[i] == r[i] {
			i++
		}
		common = common[:i]
	}
	return string(common)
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

// Pager shows content in a scrollable viewport (q or Esc when done reading; Ctrl-C returns
// ErrInterrupted, as gum pager's exit 130 ended the bash menu); long lines wrap, lines are
// numbered and / searches (n and N for the next and previous match). Without a terminal it
// prints content as is.
func (t *TTY) Pager(content string) error {
	if !t.Interactive() || !IsTerminal(t.Out) {
		_, err := io.WriteString(t.Out, content)
		return err
	}
	m, err := tea.NewProgram(newPager(content), tea.WithInput(t.In), tea.WithOutput(t.Out), tea.WithAltScreen()).Run()
	if errors.Is(err, tea.ErrInterrupted) || (err == nil && m.(pager).interrupted) {
		return ErrInterrupted
	}
	return err
}

// pager is the diff pager: gum pager's soft wrap, line numbers and / search. The content is
// wrapped to the terminal width, so no part of a changed line is cut off; a line's colour is
// carried onto its wrapped rows, and a search matches the unwrapped line.
type pager struct {
	lines   []string // content, one entry per source line (tabs expanded)
	plain   []string // lines without ANSI codes, what a search matches
	vp      viewport.Model
	rows    []string // the wrapped, numbered rows the viewport shows
	first   []int    // first[n] is the row source line n starts on
	width   int
	ready   bool
	typing  bool // the search prompt is open
	search  textinput.Model
	query   string
	matches []int // source line indexes
	at      int   // index into matches
	// interrupted is set by Ctrl-C: the operator wants out of the flow, not just out of the pager
	interrupted bool
}

func newPager(content string) pager {
	ti := textinput.New()
	ti.Prompt = "/"
	ti.CharLimit = 200
	p := pager{search: ti}
	for _, l := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		// a tab's width depends on the column it lands in, which the wrapper cannot know once the
		// gutter is in front: expand it, so a wrapped row is never wider than it was measured
		l = strings.ReplaceAll(strings.TrimRight(l, "\r"), "\t", "    ")
		p.lines = append(p.lines, l)
		p.plain = append(p.plain, ansi.Strip(l))
	}
	return p
}

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

// openSGR returns the colour sequences still in effect at the end of s (none after a reset).
func openSGR(s string) string {
	var open strings.Builder
	for _, seq := range sgr.FindAllString(s, -1) {
		if seq == "\x1b[0m" || seq == "\x1b[m" {
			open.Reset()
			continue
		}
		open.WriteString(seq)
	}
	return open.String()
}

// layout wraps every line to width and prefixes it with its number (blank on continuation rows).
// A colour open at the end of a row is re-opened after the next row's gutter, so a wrapped red
// line stays red to its end. The matches are source lines, so they survive a re-layout.
func (p *pager) layout(width int) {
	gutter := len(fmt.Sprint(len(p.lines)))
	textW := width - gutter - 1
	if textW < 10 {
		textW = 10
	}
	p.rows, p.first = p.rows[:0], p.first[:0]
	for n, l := range p.lines {
		p.first = append(p.first, len(p.rows))
		open := ""
		for k, w := range strings.Split(ansi.Wrap(l, textW, ""), "\n") {
			num := strings.Repeat(" ", gutter)
			if k == 0 {
				num = fmt.Sprintf("%*d", gutter, n+1)
			}
			row := "\x1b[2m" + num + "\x1b[0m " + open + w
			if open = openSGR(open + w); open != "" {
				row += "\x1b[0m" // the colour goes on after the next gutter, not over it
			}
			p.rows = append(p.rows, row)
		}
	}
	p.width = width
	p.vp.SetContent(strings.Join(p.rows, "\n"))
}

// lineAt is the source line shown on row.
func (p *pager) lineAt(row int) int {
	return max(sort.Search(len(p.first), func(i int) bool { return p.first[i] > row })-1, 0)
}

// find lists the lines containing q (case-insensitive, matched on the unwrapped line, so a wrap
// point does not hide a match) and moves to the first one at or below the top.
func (p *pager) find(q string) {
	p.query, p.matches, p.at = q, nil, 0
	if q == "" {
		return
	}
	lq := strings.ToLower(q)
	for i, l := range p.plain {
		if strings.Contains(strings.ToLower(l), lq) {
			p.matches = append(p.matches, i)
		}
	}
	if len(p.matches) == 0 {
		return
	}
	top := p.lineAt(p.vp.YOffset)
	for k, m := range p.matches {
		if m >= top {
			p.at = k
			break
		}
	}
	p.vp.SetYOffset(p.first[p.matches[p.at]])
}

func (p *pager) step(delta int) {
	if len(p.matches) == 0 {
		return
	}
	p.at = (p.at + delta + len(p.matches)) % len(p.matches)
	p.vp.SetYOffset(p.first[p.matches[p.at]])
}

func (p pager) Init() tea.Cmd { return nil }

func (p pager) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		top := 0
		if p.ready {
			top = p.lineAt(p.vp.YOffset) // the same line stays on top through the re-wrap
			p.vp.Width, p.vp.Height = m.Width, m.Height-1
		} else {
			p.vp = viewport.New(m.Width, m.Height-1)
			p.ready = true
		}
		p.layout(m.Width)
		p.vp.SetYOffset(p.first[top])
		return p, nil
	case tea.KeyMsg:
		if p.typing {
			switch m.String() {
			case "enter":
				p.typing = false
				p.search.Blur()
				p.find(p.search.Value())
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
		case "q", "esc":
			return p, tea.Quit
		case "ctrl+c":
			p.interrupted = true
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
	status := fmt.Sprintf(" %3.f%%  ↑/↓ PgUp/PgDn scroll, / search, n/N next/previous match, q quits, Ctrl-C aborts", p.vp.ScrollPercent()*100)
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
