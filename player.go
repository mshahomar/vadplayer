package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const (
	baseURL = "https://vadapav.mov"
	host    = "vadapav.mov"
)

// ── API types ────────────────────────────────────────────────────────────────

type Entry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
}

type DirResponse struct {
	Data struct {
		ID    string  `json:"id"`
		Name  string  `json:"name"`
		Files []Entry `json:"files"`
	} `json:"data"`
}

type SearchResponse struct {
	Data []Entry `json:"data"`
}

// ── API helpers ───────────────────────────────────────────────────────────────

func apiSearch(query string) ([]Entry, error) {
	resp, err := http.Get(baseURL + "/api/s/" + url.PathEscape(query))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var sr SearchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, err
	}
	return sr.Data, nil
}

func apiDir(id string) ([]Entry, string, error) {
	resp, err := http.Get(baseURL + "/api/d/" + url.PathEscape(id))
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var dr DirResponse
	if err := json.Unmarshal(body, &dr); err != nil {
		return nil, "", err
	}
	return dr.Data.Files, dr.Data.Name, nil
}

func streamURL(id string) string {
	return baseURL + "/f/" + id
}

func playWithPlayer(fileURL, player string) error {
	var cmd *exec.Cmd
	switch player {
	case "mpv":
		cmd = exec.Command("mpv", "--no-terminal", fileURL)
	case "ffplay":
		cmd = exec.Command("ffplay", "-autoexit", fileURL)
	default:
		return fmt.Errorf("unknown player: %s", player)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ── TUI ───────────────────────────────────────────────────────────────────────

var (
	titleStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205")).Padding(0, 1)
	statusStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Italic(true)
	selectedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	errorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	helpStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	playerStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
)

type state int

const (
	stateSearch state = iota
	stateLoading
	stateBrowse
	stateSelectPlayer
	statePlaying
	stateError
)

// list.Item implementation
type entryItem struct{ Entry }

func (e entryItem) Title() string {
	if e.Dir {
		return "📁 " + e.Name
	}
	return "🎬 " + e.Name
}
func (e entryItem) Description() string { return e.ID }
func (e entryItem) FilterValue() string { return e.Name }

type model struct {
	state      state
	input      textinput.Model
	spinner    spinner.Model
	list       list.Model
	stack      [][]Entry // navigation stack
	stackNames []string
	player     string
	players    []string
	playerIdx  int
	statusMsg  string
	errMsg     string
	width      int
	height     int
}

// tea.Msg types
type (
	searchDoneMsg struct{ entries []Entry }
	dirDoneMsg    struct {
		entries []Entry
		name    string
	}
)
type errMsg struct{ err error }

func newModel() model {
	ti := textinput.New()
	ti.Placeholder = "Search movies, shows… (min 4 chars)"
	ti.Focus()
	ti.CharLimit = 120
	ti.Width = 60

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))

	delegate := list.NewDefaultDelegate()
	delegate.Styles.SelectedTitle = selectedStyle
	delegate.Styles.SelectedDesc = statusStyle

	l := list.New(nil, delegate, 0, 0)
	l.SetShowStatusBar(true)
	l.SetFilteringEnabled(true)
	l.Styles.Title = titleStyle
	l.SetShowHelp(true)

	return model{
		state:   stateSearch,
		input:   ti,
		spinner: sp,
		list:    l,
		players: []string{"mpv", "ffplay"},
	}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, m.spinner.Tick)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.list.SetSize(msg.Width, msg.Height-6)

	case tea.KeyMsg:
		switch m.state {
		case stateSearch:
			switch msg.String() {
			case "enter":
				q := strings.TrimSpace(m.input.Value())
				if len(q) < 4 {
					m.errMsg = "Query must be at least 4 characters."
					return m, nil
				}
				m.errMsg = ""
				m.state = stateLoading
				m.statusMsg = "Searching for \"" + q + "\"…"
				return m, doSearch(q)
			case "ctrl+c", "esc":
				return m, tea.Quit
			}

		case stateBrowse:
			switch msg.String() {
			case "ctrl+c", "q":
				return m, tea.Quit
			case "backspace", "esc":
				if len(m.stack) > 1 {
					m.stack = m.stack[:len(m.stack)-1]
					m.stackNames = m.stackNames[:len(m.stackNames)-1]
					m.setListItems(m.stack[len(m.stack)-1])
					m.list.Title = m.stackNames[len(m.stackNames)-1]
					return m, nil
				}
				// go back to search
				m.state = stateSearch
				m.input.SetValue("")
				m.input.Focus()
				m.stack = nil
				m.stackNames = nil
				return m, textinput.Blink
			case "enter":
				item, ok := m.list.SelectedItem().(entryItem)
				if !ok {
					return m, nil
				}
				if item.Dir {
					m.state = stateLoading
					m.statusMsg = "Opening " + item.Name + "…"
					return m, doDir(item.ID)
				}
				// file — select player
				m.state = stateSelectPlayer
				m.playerIdx = 0
				m.statusMsg = item.ID
				return m, nil
			}

		case stateSelectPlayer:
			switch msg.String() {
			case "ctrl+c", "q":
				return m, tea.Quit
			case "esc":
				m.state = stateBrowse
				return m, nil
			case "up", "k":
				if m.playerIdx > 0 {
					m.playerIdx--
				}
			case "down", "j":
				if m.playerIdx < len(m.players)-1 {
					m.playerIdx++
				}
			case "enter", " ":
				m.player = m.players[m.playerIdx]
				fileURL := streamURL(m.statusMsg)
				m.state = statePlaying
				return m, doPlay(fileURL, m.player)
			}

		case statePlaying, stateError:
			switch msg.String() {
			case "ctrl+c", "q", "esc", "enter":
				m.state = stateBrowse
				return m, nil
			}
		}

	case searchDoneMsg:
		m.state = stateBrowse
		m.stack = [][]Entry{msg.entries}
		m.stackNames = []string{"Search Results"}
		m.list.Title = "Search Results"
		m.setListItems(msg.entries)
		return m, nil

	case dirDoneMsg:
		m.state = stateBrowse
		m.stack = append(m.stack, msg.entries)
		m.stackNames = append(m.stackNames, msg.name)
		m.list.Title = msg.name
		m.setListItems(msg.entries)
		return m, nil

	case errMsg:
		m.state = stateError
		m.errMsg = msg.err.Error()
		return m, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	}

	// delegate to sub-components
	switch m.state {
	case stateSearch:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	case stateBrowse:
		var cmd tea.Cmd
		m.list, cmd = m.list.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) setListItems(entries []Entry) {
	items := make([]list.Item, len(entries))
	for i, e := range entries {
		items[i] = entryItem{e}
	}
	m.list.SetItems(items)
	m.list.ResetSelected()
}

func (m model) View() string {
	switch m.state {
	case stateSearch:
		var b strings.Builder
		b.WriteString(titleStyle.Render("🍿  vadapav.mov player") + "\n\n")
		b.WriteString("  " + m.input.View() + "\n\n")
		if m.errMsg != "" {
			b.WriteString("  " + errorStyle.Render("⚠  "+m.errMsg) + "\n")
		}
		b.WriteString("\n" + helpStyle.Render("  enter: search   ctrl+c: quit"))
		return b.String()

	case stateLoading:
		return "\n  " + m.spinner.View() + " " + statusStyle.Render(m.statusMsg)

	case stateBrowse:
		return m.list.View() +
			"\n" + helpStyle.Render("  enter: open   backspace/esc: back   q: quit")

	case stateSelectPlayer:
		var b strings.Builder
		b.WriteString(titleStyle.Render("Choose a player") + "\n\n")
		for i, p := range m.players {
			if i == m.playerIdx {
				b.WriteString("  " + playerStyle.Render("▶ "+p) + "\n")
			} else {
				b.WriteString("    " + p + "\n")
			}
		}
		b.WriteString("\n" + helpStyle.Render("  ↑/↓: navigate   enter: play   esc: back"))
		return b.String()

	case statePlaying:
		return "\n  " + playerStyle.Render("▶ Playing in "+m.player+"…") +
			"\n\n" + helpStyle.Render("  (press any key to return when done)")

	case stateError:
		return "\n  " + errorStyle.Render("Error: "+m.errMsg) +
			"\n\n" + helpStyle.Render("  press any key to go back")
	}
	return ""
}

// ── Commands ──────────────────────────────────────────────────────────────────

func doSearch(query string) tea.Cmd {
	return func() tea.Msg {
		entries, err := apiSearch(query)
		if err != nil {
			return errMsg{err}
		}
		return searchDoneMsg{entries}
	}
}

func doDir(id string) tea.Cmd {
	return func() tea.Msg {
		entries, name, err := apiDir(id)
		if err != nil {
			return errMsg{err}
		}
		return dirDoneMsg{entries, name}
	}
}

func doPlay(fileURL, player string) tea.Cmd {
	return func() tea.Msg {
		// tea.ExecProcess would be ideal but we support plain Run too
		if err := playWithPlayer(fileURL, player); err != nil {
			return errMsg{err}
		}
		return nil
	}
}

// ── Main ──────────────────────────────────────────────────────────────────────

func usage() {
	fmt.Fprintf(os.Stderr, `vadapav — interactive CLI player for vadapav.mov

Usage:
  vadapav                        Interactive TUI (default)
  vadapav search <query>         Print search results as JSON
  vadapav play   <fileID>        Stream a file with mpv (or ffplay as fallback)
  vadapav play   <fileID> mpv
  vadapav play   <fileID> ffplay

Examples:
  vadapav
  vadapav search "severance"
  vadapav play abc-123-def
`)
}

func main() {
	args := os.Args[1:]

	if len(args) == 0 {
		// ── Interactive TUI ──
		p := tea.NewProgram(newModel(), tea.WithAltScreen())
		if _, err := p.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		return
	}

	switch args[0] {
	case "search":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: vadapav search <query>")
			os.Exit(1)
		}
		entries, err := apiSearch(args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(entries)

	case "play":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: vadapav play <fileID> [mpv|ffplay]")
			os.Exit(1)
		}
		fileID := args[1]
		player := "mpv"
		if len(args) >= 3 {
			player = args[2]
		}
		// fallback: if mpv not found, try ffplay
		if _, err := exec.LookPath(player); err != nil {
			for _, alt := range []string{"mpv", "ffplay"} {
				if _, e := exec.LookPath(alt); e == nil {
					fmt.Fprintf(os.Stderr, "warning: %s not found, using %s\n", player, alt)
					player = alt
					break
				}
			}
		}
		u := streamURL(fileID)
		fmt.Fprintln(os.Stderr, "Streaming:", u, "via", player)
		if err := playWithPlayer(u, player); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

	case "ls", "dir":
		id := ""
		if len(args) >= 2 {
			id = args[1]
		}
		var (
			entries []Entry
			name    string
			err     error
		)
		if id == "" {
			resp, e := http.Get(baseURL + "/api/d")
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
				os.Exit(1)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			var dr DirResponse
			json.Unmarshal(body, &dr)
			entries = dr.Data.Files
			name = "root"
		} else {
			entries, name, err = apiDir(id)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		fmt.Println("Directory:", name)
		fmt.Println(strings.Repeat("─", 60))
		w := strconv.Itoa(len(strconv.Itoa(len(entries))))
		for i, e := range entries {
			icon := "🎬"
			if e.Dir {
				icon = "📁"
			}
			fmt.Printf("%"+w+"d. %s %-40s  %s\n", i+1, icon, e.Name, e.ID)
		}

	default:
		usage()
		os.Exit(1)
	}
}
