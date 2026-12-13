package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"vadapav/internal/provider"
)

var (
	titleStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205")).Padding(0, 1)
	statusStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Italic(true)
	selectedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	errorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	warnStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	helpStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	playerStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
)

type appState int

const (
	stateSearch appState = iota
	stateLoading
	stateBrowse
	stateSelectPlayer
	stateError
)

type entryItem struct{ provider.Entry }

func (e entryItem) Title() string {
	icon := "🎬"
	if e.Dir {
		icon = "📁"
	}
	return fmt.Sprintf("%s [%s] %s", icon, e.Provider, e.Name)
}
func (e entryItem) Description() string { return e.Info }
func (e entryItem) FilterValue() string { return e.Name }

type model struct {
	agg        *provider.Aggregator
	state      appState
	input      textinput.Model
	spinner    spinner.Model
	list       list.Model
	stack      [][]provider.Entry
	stackNames []string
	selected   provider.Entry
	playerIdx  int
	statusMsg  string
	warnMsg    string
	errMsg     string
}

type (
	searchDoneMsg struct{ r provider.Results }
	dirDoneMsg    struct {
		entries []provider.Entry
		name    string
	}
	resolvedMsg struct{ url string }
	playDoneMsg struct{ err error }
	errMsg      struct{ err error }
)

func newModel(agg *provider.Aggregator) model {
	names := make([]string, len(agg.Providers))
	for i, p := range agg.Providers {
		names[i] = p.Name()
	}
	ti := textinput.New()
	ti.Placeholder = "Search movies, TV series — English, 한국어, 日本語 (" + strings.Join(names, ", ") + ")"
	ti.Focus()
	ti.CharLimit = 120
	ti.Width = 70

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))

	d := list.NewDefaultDelegate()
	d.Styles.SelectedTitle = selectedStyle
	d.Styles.SelectedDesc = statusStyle
	l := list.New(nil, d, 0, 0)
	l.SetShowStatusBar(true)
	l.SetFilteringEnabled(true)
	l.Styles.Title = titleStyle

	return model{agg: agg, state: stateSearch, input: ti, spinner: sp, list: l}
}

func (m model) Init() tea.Cmd { return tea.Batch(textinput.Blink, m.spinner.Tick) }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.list.SetSize(msg.Width, msg.Height-7)

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		switch m.state {
		case stateSearch:
			switch msg.String() {
			case "enter":
				q := strings.TrimSpace(m.input.Value())
				if len([]rune(q)) < 2 {
					m.errMsg = "Type at least 2 characters."
					return m, nil
				}
				m.errMsg, m.state = "", stateLoading
				m.statusMsg = fmt.Sprintf("Searching %d providers for %q…", len(m.agg.Providers), q)
				return m, m.cmdSearch(q)
			case "esc":
				return m, tea.Quit
			}

		case stateBrowse:
			if m.list.FilterState() == list.Filtering {
				break // let the list handle typing in its filter
			}
			switch msg.String() {
			case "q":
				return m, tea.Quit
			case "backspace", "esc":
				if len(m.stack) > 1 {
					m.stack, m.stackNames = m.stack[:len(m.stack)-1], m.stackNames[:len(m.stackNames)-1]
					m.setListItems(m.stack[len(m.stack)-1])
					m.list.Title = m.stackNames[len(m.stackNames)-1]
					return m, nil
				}
				m.state, m.stack, m.stackNames, m.warnMsg = stateSearch, nil, nil, ""
				m.input.SetValue("")
				m.input.Focus()
				return m, textinput.Blink
			case "enter":
				item, ok := m.list.SelectedItem().(entryItem)
				if !ok {
					return m, nil
				}
				if item.Dir {
					m.state = stateLoading
					m.statusMsg = "Opening " + item.Name + "…"
					return m, m.cmdDir(item.Entry)
				}
				m.selected, m.playerIdx, m.state = item.Entry, 0, stateSelectPlayer
				return m, nil
			}

		case stateSelectPlayer:
			switch msg.String() {
			case "q":
				return m, tea.Quit
			case "esc":
				m.state = stateBrowse
			case "up", "k":
				if m.playerIdx > 0 {
					m.playerIdx--
				}
			case "down", "j":
				if m.playerIdx < len(players)-1 {
					m.playerIdx++
				}
			case "enter", " ":
				m.state = stateLoading
				m.statusMsg = "Resolving stream for " + m.selected.Name + "…"
				return m, m.cmdResolve(m.selected, players[m.playerIdx])
			}
			return m, nil

		case stateError:
			m.state, m.errMsg = stateBrowse, ""
			if m.stack == nil {
				m.state = stateSearch
			}
			return m, nil
		}

	case searchDoneMsg:
		m.state = stateBrowse
		m.stack = [][]provider.Entry{msg.r.Entries}
		m.stackNames = []string{fmt.Sprintf("Search results (%d)", len(msg.r.Entries))}
		m.list.Title = m.stackNames[0]
		m.setListItems(msg.r.Entries)
		m.warnMsg = providerErrors(msg.r.Errors)
		if len(msg.r.Queries) > 1 {
			also := "also searched: " + strings.Join(msg.r.Queries[1:], " · ")
			m.warnMsg = strings.TrimLeft(m.warnMsg+"\n"+also, "\n")
		}
		return m, nil

	case dirDoneMsg:
		m.state = stateBrowse
		m.stack = append(m.stack, msg.entries)
		m.stackNames = append(m.stackNames, msg.name)
		m.list.Title = msg.name
		m.setListItems(msg.entries)
		return m, nil

	case resolvedMsg:
		cmd, err := playerCmd(players[m.playerIdx], msg.url)
		if err != nil {
			return m.fail(err), nil
		}
		m.state = stateBrowse
		return m, tea.ExecProcess(cmd, func(err error) tea.Msg { return playDoneMsg{err} })

	case playDoneMsg:
		if msg.err != nil {
			return m.fail(fmt.Errorf("%s exited: %w", players[m.playerIdx], msg.err)), nil
		}
		return m, nil

	case errMsg:
		return m.fail(msg.err), nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}

	var cmd tea.Cmd
	switch m.state {
	case stateSearch:
		m.input, cmd = m.input.Update(msg)
	case stateBrowse:
		m.list, cmd = m.list.Update(msg)
	}
	return m, cmd
}

func (m model) fail(err error) model {
	m.state, m.errMsg = stateError, err.Error()
	return m
}

func (m *model) setListItems(entries []provider.Entry) {
	items := make([]list.Item, len(entries))
	for i, e := range entries {
		items[i] = entryItem{e}
	}
	m.list.SetItems(items)
	m.list.ResetSelected()
}

func providerErrors(errs map[string]error) string {
	if len(errs) == 0 {
		return ""
	}
	names := make([]string, 0, len(errs))
	for n := range errs {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		msg := errs[n].Error()
		if len(msg) > 120 {
			msg = msg[:120] + "…"
		}
		fmt.Fprintf(&b, "⚠ %s failed: %s\n", n, msg)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m model) View() string {
	switch m.state {
	case stateSearch:
		var b strings.Builder
		b.WriteString(titleStyle.Render("🍿  vadplayer — free & public-domain video") + "\n\n")
		b.WriteString("  " + m.input.View() + "\n\n")
		if m.errMsg != "" {
			b.WriteString("  " + errorStyle.Render("⚠  "+m.errMsg) + "\n")
		}
		b.WriteString("\n" + helpStyle.Render("  enter: search   esc/ctrl+c: quit"))
		return b.String()
	case stateLoading:
		return "\n  " + m.spinner.View() + " " + statusStyle.Render(m.statusMsg)
	case stateBrowse:
		v := m.list.View()
		if m.warnMsg != "" {
			v += "\n" + warnStyle.Render(m.warnMsg)
		}
		return v + "\n" + helpStyle.Render("  enter: open/play   /: filter   backspace/esc: back   q: quit")
	case stateSelectPlayer:
		var b strings.Builder
		b.WriteString(titleStyle.Render("Play "+m.selected.Name+" with") + "\n\n")
		for i, p := range players {
			if i == m.playerIdx {
				b.WriteString("  " + playerStyle.Render("▶ "+p) + "\n")
			} else {
				b.WriteString("    " + p + "\n")
			}
		}
		b.WriteString("\n" + helpStyle.Render("  ↑/↓: choose   enter: play   esc: back"))
		return b.String()
	case stateError:
		return "\n  " + errorStyle.Render("Error: "+m.errMsg) + "\n\n" + helpStyle.Render("  press any key to go back")
	}
	return ""
}

func (m model) cmdSearch(q string) tea.Cmd {
	return func() tea.Msg {
		return searchDoneMsg{m.agg.Search(context.Background(), q)}
	}
}

func (m model) cmdDir(e provider.Entry) tea.Cmd {
	return func() tea.Msg {
		p, ok := m.agg.Get(e.Provider)
		if !ok {
			return errMsg{fmt.Errorf("unknown provider %q", e.Provider)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		name, entries, err := p.List(ctx, e.ID)
		if err != nil {
			return errMsg{err}
		}
		return dirDoneMsg{entries, name}
	}
}

func (m model) cmdResolve(e provider.Entry, player string) tea.Cmd {
	return func() tea.Msg {
		p, ok := m.agg.Get(e.Provider)
		if !ok {
			return errMsg{fmt.Errorf("unknown provider %q", e.Provider)}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		u, err := p.Resolve(ctx, e)
		if err == nil {
			u, err = streamFor(ctx, player, u)
		}
		if err != nil {
			return errMsg{err}
		}
		return resolvedMsg{u}
	}
}
