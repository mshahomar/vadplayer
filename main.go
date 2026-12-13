package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"vadapav/internal/httpx"
	"vadapav/internal/provider"
)

func usage() {
	fmt.Fprintf(os.Stderr, `vadplayer - search and stream free, public-domain and openly licensed video

Usage:
  vadplayer [-p providers]                          Interactive TUI (default)
  vadplayer [-p providers] search <query>           Search all providers, print JSON
  vadplayer ls   <provider> <id>                    List files in a result (archive items)
  vadplayer play <provider> <id> [mpv|ffplay]       Stream a file

Providers (default: %s; or set VADPLAYER_PROVIDERS):
  archive   Internet Archive: public-domain films, classic TV and serials
  commons   Wikimedia Commons: public-domain films, newsreels, cartoons
  peertube  PeerTube network via SepiaSearch: openly published videos
  korean    Official YouTube channels: Korean Film Archive, KBS WORLD, KBS Drama
  japanese  Official YouTube channels: Toei, GUNDAM CHANNEL, Muse Asia, Ani-One Asia
  vadapav   vadapav.mov (opt-in; its DNS currently has no address record)

korean and japanese need yt-dlp, and are on by default when it is installed.
Queries in Korean or Japanese also search the title's English (and other)
names from Wikidata, e.g. 오발탄 also searches "The Aimless Bullet".

Examples:
  vadplayer search "night of the living dead"
  vadplayer ls archive night_of_the_living_dead_dvd
  vadplayer -p archive,peertube search "dick tracy"
  vadplayer search 七人の侍
  vadplayer ls korean pl:<playlist-id>          (series playlists)
`, strings.Join(provider.DefaultNames(), ","))
}

func main() {
	flag.Usage = usage
	provFlag := flag.String("p", "", "comma-separated providers")
	flag.Parse()

	names := provider.DefaultNames()
	if v := os.Getenv("VADPLAYER_PROVIDERS"); v != "" {
		names = strings.Split(v, ",")
	}
	if *provFlag != "" {
		names = strings.Split(*provFlag, ",")
	}

	client := httpx.New(httpx.Config{PerHost: provider.HostLimits})
	provs, err := provider.New(names, client)
	if err != nil {
		fatal(err)
	}
	agg := &provider.Aggregator{Providers: provs, Expander: provider.NewWikidata(client)}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	args := flag.Args()
	if len(args) == 0 {
		if _, err := tea.NewProgram(newModel(agg), tea.WithAltScreen()).Run(); err != nil {
			fatal(err)
		}
		return
	}

	switch args[0] {
	case "search":
		if len(args) < 2 {
			fatal(fmt.Errorf("usage: vadplayer search <query>"))
		}
		r := agg.Search(ctx, strings.Join(args[1:], " "))
		errs := map[string]string{}
		for n, e := range r.Errors {
			errs[n] = e.Error()
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(struct {
			Queries []string          `json:"queries"`
			Results []provider.Entry  `json:"results"`
			Errors  map[string]string `json:"errors,omitempty"`
		}{r.Queries, r.Entries, errs})
		if len(r.Entries) == 0 && len(errs) > 0 {
			os.Exit(1)
		}

	case "ls", "dir":
		p, id := need(agg, args, "ls <provider> <id>")
		name, entries, err := p.List(ctx, id)
		if err != nil {
			fatal(err)
		}
		fmt.Println(name)
		fmt.Println(strings.Repeat("─", 60))
		for i, e := range entries {
			fmt.Printf("%3d. %-50s %10s  %s\n", i+1, e.Name, e.Info, e.ID)
		}

	case "play":
		p, id := need(agg, args, "play <provider> <id> [mpv|ffplay]")
		want := "mpv"
		if len(args) >= 4 {
			want = args[3]
		}
		player := firstInstalled(want)
		u, err := p.Resolve(ctx, provider.Entry{Provider: p.Name(), ID: id})
		if err == nil {
			u, err = streamFor(ctx, player, u)
		}
		if err != nil {
			fatal(err)
		}
		cmd, err := playerCmd(player, u)
		if err != nil {
			fatal(err)
		}
		fmt.Fprintln(os.Stderr, "Streaming", u, "with", player)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fatal(err)
		}

	default:
		usage()
		os.Exit(2)
	}
}

func need(agg *provider.Aggregator, args []string, use string) (provider.Provider, string) {
	if len(args) < 3 {
		fatal(fmt.Errorf("usage: vadplayer %s", use))
	}
	p, ok := agg.Get(args[1])
	if !ok {
		fatal(fmt.Errorf("provider %q is not enabled (use -p)", args[1]))
	}
	return p, args[2]
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
