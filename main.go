package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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

// ── API types ─────────────────────────────────────────────────────────────────

// Entry is the normalised in-memory representation used throughout the TUI.
type Entry struct {
	ID   string
	Name string
	Dir  bool
}

// apiItem matches the current JSON shape:
// {"id":…,"name":…,"type":"folder"|"file","mimeType":…}
type apiItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	MimeType string `json:"mimeType"`
}

func (i apiItem) toEntry() Entry {
	return Entry{
		ID:   i.ID,
		Name: i.Name,
		Dir:  i.Type == "folder" || i.MimeType == "drive/folder",
	}
}

func toEntries(items []apiItem) []Entry {
	out := make([]Entry, len(items))
	for i, it := range items {
		out[i] = it.toEntry()
	}
	return out
}

// ── HTTP client with automatic DNS fallback ───────────────────────────────────

// resolvedIP caches the Google-DNS IP so we only look it up once per run.
var resolvedIP string

// resolveViaGoogle resolves host using Google's public DNS (8.8.8.8).
func resolveViaGoogle() (string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", "8.8.8.8:53")
		},
	}
	addrs, err := r.LookupHost(context.Background(), host)
	if err != nil || len(addrs) == 0 {
		return "", fmt.Errorf("google DNS lookup failed: %w", err)
	}
	// Prefer IPv4 — IPv6 may not be routable on all networks
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a, nil
		}
	}
	return addrs[0], nil
}

// clientWithIP returns an *http.Client whose dialer always connects to ip,
// bypassing whatever the OS DNS would say.
func clientWithIP(ip string) *http.Client {
	d := &net.Dialer{}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				_, port, _ := net.SplitHostPort(addr)
				return d.DialContext(ctx, network, ip+":"+port)
			},
		},
	}
}

// doGet fetches baseURL+path. On connection failure it automatically retries
// using an IP resolved via Google DNS (works around ISP-level TCP/DNS blocks).
func doGet(path string) ([]byte, error) {
	target := baseURL + path

	// Attempt 1: normal OS DNS
	resp, err := http.Get(target)
	if err == nil {
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}

	// Attempt 2: Google DNS fallback
	if resolvedIP == "" {
		ip, rerr := resolveViaGoogle()
		if rerr != nil {
			return nil, fmt.Errorf("connect failed (%v); DNS fallback also failed: %w", err, rerr)
		}
		resolvedIP = ip
	}

	resp2, err2 := clientWithIP(resolvedIP).Get(target)
	if err2 != nil {
		return nil, fmt.Errorf("connect failed with both normal and fallback DNS: %w", err2)
	}
	defer resp2.Body.Close()
	return io.ReadAll(resp2.Body)
}

// ── Response parsing ──────────────────────────────────────────────────────────

// parseItems handles multiple response shapes the API has used over time:
//
//	Current : {"items":[…]}
//	Older A : {"data":[…]}
//	Older B : {"data":{"files":[…]}}
func parseItems(body []byte) ([]Entry, error) {
	// Current shape: top-level "items"
	var current struct {
		Items []apiItem `json:"items"`
	}
	if err := json.Unmarshal(body, &current); err == nil && len(current.Items) > 0 {
		return toEntries(current.Items), nil
	}

	// Older shape A: "data" is an array
	var oldArray struct {
		Data []apiItem `json:"data"`
	}
	if err := json.Unmarshal(body, &oldArray); err == nil && len(oldArray.Data) > 0 {
		return toEntries(oldArray.Data), nil
	}

	// Older shape B: "data" is an object with "files" or "items"
	var oldObj struct {
		Data struct {
			Files []apiItem `json:"files"`
			Items []apiItem `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &oldObj); err == nil {
		src := oldObj.Data.Files
		if len(oldObj.Data.Items) > 0 {
			src = oldObj.Data.Items
		}
		if len(src) > 0 {
			return toEntries(src), nil
		}
	}

	return []Entry{}, nil
}

// ── API helpers ───────────────────────────────────────────────────────────────

func apiSearch(query string) ([]Entry, error) {
	body, err := doGet("/api/s/" + url.PathEscape(query))
	if err != nil {
		return nil, err
	}
	return parseItems(body)
}

func apiDir(id string) ([]Entry, string, error) {
	path := "/api/d"
	if id != "" {
		path += "/" + url.PathEscape(id)
	}
	body, err := doGet(path)
	if err != nil {
		return nil, "", err
	}
	entries, err := parseItems(body)
	if err != nil {
		return nil, "", err
	}
	// Extract folder name from whichever shape the response uses
	var nameHolder struct {
		Name string `json:"name"`
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	json.Unmarshal(body, &nameHolder)
	name := nameHolder.Name
	if name == "" {
		name = nameHolder.Data.Name
	}
	if name == "" {
		name = id
	}
	if name == "" {
		name = "root"
	}
	return entries, name, nil
}

func streamURL(id string) string {
	return baseURL + "/f/" + id
}

// startTCPProxy starts a local TCP listener that forwards all connections to
// resolvedIP:443. This lets the player connect to "localhost" while the TCP
// traffic actually goes to the ISP-bypassed IP. TLS is handled end-to-end by
// the player (SNI = vadapav.mov), so certs validate normally.
func startTCPProxy() (localPort int, stop func(), err error) {
	if resolvedIP == "" {
		ip, rerr := resolveViaGoogle()
		if rerr != nil {
			return 0, nil, fmt.Errorf("DNS fallback failed: %w", rerr)
		}
		resolvedIP = ip
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, err
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-ctx.Done():
				default:
				}
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				server, err := net.Dial("tcp", resolvedIP+":443")
				if err != nil {
					return
				}
				defer server.Close()
				done := make(chan struct{}, 2)
				go func() { io.Copy(server, client); done <- struct{}{} }()
				go func() { io.Copy(client, server); done <- struct{}{} }()
				<-done
			}(conn)
		}
	}()

	stop = func() { cancel(); ln.Close() }
	return port, stop, nil
}

// ── Player ────────────────────────────────────────────────────────────────────

func playWithPlayer(fileID, player string) error {
	// Start a local TCP proxy so the player connects to 127.0.0.1 but traffic
	// is forwarded to the resolved IP — bypassing ISP block while keeping TLS
	// SNI intact (the player still uses vadapav.mov as the hostname).
	port, stop, err := startTCPProxy()
	if err != nil {
		return fmt.Errorf("could not start proxy: %w", err)
	}
	defer stop()

	// e.g. https://vadapav.mov:2345/f/<id>  →  localhost proxy → real IP:443
	proxyURL := fmt.Sprintf("https://%s:%d/f/%s", host, port, fileID)

	var cmd *exec.Cmd
	switch player {
	case "mpv":
		cmd = exec.Command("mpv", "--no-terminal", proxyURL)
	case "ffplay":
		cmd = exec.Command("ffplay", "-autoexit", proxyURL)
	default:
		return fmt.Errorf("unknown player: %s", player)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ── TUI styles ────────────────────────────────────────────────────────────────

var (
	titleStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205")).Padding(0, 1)
	statusStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Italic(true)
	selectedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	errorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	helpStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	playerStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
)

// ── TUI state machine ─────────────────────────────────────────────────────────

type appState int

const (
	stateSearch appState = iota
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
	state      appState
	input      textinput.Model
	spinner    spinner.Model
	list       list.Model
	stack      [][]Entry
	stackNames []string
	player     string
	players    []string
	playerIdx  int
	statusMsg  string // doubles as selectedFileID in stateSelectPlayer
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
	ti.Placeholder = "Search movies, shows... (min 4 chars)"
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
				m.statusMsg = "Searching for \"" + q + "\"..."
				return m, cmdSearch(q)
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
				// back to search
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
					m.statusMsg = "Opening " + item.Name + "..."
					return m, cmdDir(item.ID)
				}
				// file: pick player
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
				m.state = statePlaying
				return m, cmdPlay(m.statusMsg, m.player)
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

	// Delegate remaining input to focused sub-component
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
		b.WriteString("\n" + helpStyle.Render("  up/down: navigate   enter: play   esc: back"))
		return b.String()

	case statePlaying:
		return "\n  " + playerStyle.Render("▶ Playing in "+m.player+"...") +
			"\n\n" + helpStyle.Render("  (press any key to return when done)")

	case stateError:
		return "\n  " + errorStyle.Render("Error: "+m.errMsg) +
			"\n\n" + helpStyle.Render("  press any key to go back")
	}
	return ""
}

// ── Tea commands ──────────────────────────────────────────────────────────────

func cmdSearch(query string) tea.Cmd {
	return func() tea.Msg {
		entries, err := apiSearch(query)
		if err != nil {
			return errMsg{err}
		}
		return searchDoneMsg{entries}
	}
}

func cmdDir(id string) tea.Cmd {
	return func() tea.Msg {
		entries, name, err := apiDir(id)
		if err != nil {
			return errMsg{err}
		}
		return dirDoneMsg{entries, name}
	}
}

func cmdPlay(fileID, player string) tea.Cmd {
	return func() tea.Msg {
		if err := playWithPlayer(fileID, player); err != nil {
			return errMsg{err}
		}
		return nil
	}
}

// ── CLI subcommands ───────────────────────────────────────────────────────────

func usage() {
	fmt.Fprintf(os.Stderr, `vadapav - interactive CLI player for vadapav.mov

Usage:
  vadapav                        Interactive TUI (default)
  vadapav search <query>         Print search results as JSON
  vadapav play   <fileID>        Stream with mpv (fallback: ffplay)
  vadapav play   <fileID> mpv
  vadapav play   <fileID> ffplay
  vadapav ls [idOrPath]          List directory

Note: if your ISP blocks vadapav.mov the tool automatically retries
      the request using Google DNS (8.8.8.8) to bypass the block.
`)
}

func main() {
	args := os.Args[1:]

	if len(args) == 0 {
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
		if _, err := exec.LookPath(player); err != nil {
			for _, alt := range []string{"mpv", "ffplay"} {
				if _, e := exec.LookPath(alt); e == nil {
					fmt.Fprintf(os.Stderr, "warning: %s not found, using %s\n", player, alt)
					player = alt
					break
				}
			}
		}
		fmt.Fprintln(os.Stderr, "Streaming file ID:", fileID, "via", player)
		if err := playWithPlayer(fileID, player); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

	case "ls", "dir":
		id := ""
		if len(args) >= 2 {
			id = args[1]
		}
		entries, name, err := apiDir(id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("Directory:", name)
		fmt.Println(strings.Repeat("-", 60))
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
