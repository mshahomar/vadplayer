// Package provider defines video sources and searches several of them at once.
package provider

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"vadapav/internal/httpx"
)

// Entry is one search result or folder entry from any provider.
type Entry struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Dir      bool   `json:"dir"`            // true: List it to see its files
	Info     string `json:"info,omitempty"` // year, duration, size, host…
	URL      string `json:"url,omitempty"`  // direct media URL, when already known
}

// Provider is one video source.
type Provider interface {
	Name() string
	Search(ctx context.Context, query string) ([]Entry, error)
	// List returns the playable files inside a Dir entry, and a display name.
	List(ctx context.Context, id string) (string, []Entry, error)
	// Resolve returns a media URL that mpv or ffplay can open.
	Resolve(ctx context.Context, e Entry) (string, error)
}

// Default is the provider set used when none is chosen.
var Default = []string{"archive", "commons", "peertube"}

// New builds the named providers, sharing c so that rate limits are per host.
func New(names []string, c *httpx.Client) ([]Provider, error) {
	var out []Provider
	for _, n := range names {
		switch strings.TrimSpace(strings.ToLower(n)) {
		case "archive":
			out = append(out, NewArchive(c))
		case "commons":
			out = append(out, NewCommons(c))
		case "peertube":
			out = append(out, NewPeerTube(c))
		case "vadapav":
			out = append(out, NewVadapav())
		case "":
		default:
			return nil, fmt.Errorf("unknown provider %q (have: archive, commons, peertube, vadapav)", n)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no providers selected")
	}
	return out, nil
}

// HostLimits are polite request rates for the public APIs used here.
var HostLimits = map[string]httpx.Limit{
	"archive.org":           {RPS: 2, Burst: 4},
	"commons.wikimedia.org": {RPS: 2, Burst: 2},
	"sepiasearch.org":       {RPS: 1, Burst: 2},
}

// Results is a merged search across providers. A provider that failed is in
// Errors; the others' results are still returned.
type Results struct {
	Entries []Entry
	Errors  map[string]error
}

// Aggregator searches all its providers concurrently.
type Aggregator struct {
	Providers []Provider
	Timeout   time.Duration // per provider; default 25s
}

func (a *Aggregator) Get(name string) (Provider, bool) {
	for _, p := range a.Providers {
		if p.Name() == name {
			return p, true
		}
	}
	return nil, false
}

// Search queries every provider in parallel and ranks the merged results by
// how well each title matches the query.
func (a *Aggregator) Search(ctx context.Context, query string) Results {
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	type res struct {
		name    string
		entries []Entry
		err     error
	}
	ch := make(chan res, len(a.Providers))
	var wg sync.WaitGroup
	for _, p := range a.Providers {
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			e, err := p.Search(ctx, query)
			ch <- res{p.Name(), e, err}
		}(p)
	}
	wg.Wait()
	close(ch)

	out := Results{Errors: map[string]error{}}
	order := map[string]int{}
	for i, p := range a.Providers {
		order[p.Name()] = i
	}
	type ranked struct {
		e     Entry
		score float64
		pos   int // position in its provider's own ranking
	}
	q := tokens(query)
	var all []ranked
	for r := range ch {
		if r.err != nil {
			out.Errors[r.name] = r.err
		}
		for i, e := range r.entries {
			all = append(all, ranked{e, score(q, e.Name), i})
		}
	}
	// Best match first; on equal scores, interleave providers by their own
	// ranking so one large result set does not bury the others.
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.pos != b.pos {
			return a.pos < b.pos
		}
		return order[a.e.Provider] < order[b.e.Provider]
	})
	out.Entries = make([]Entry, len(all))
	for i, r := range all {
		out.Entries[i] = r.e
	}
	return out
}

// score is the share of query words found in name, with a bonus when the
// name starts with the query.
func score(q []string, name string) float64 {
	if len(q) == 0 {
		return 0
	}
	n := tokens(name)
	have := map[string]bool{}
	for _, t := range n {
		have[t] = true
	}
	hit := 0
	for _, t := range q {
		if have[t] {
			hit++
		}
	}
	s := float64(hit) / float64(len(q))
	if len(n) >= len(q) && strings.Join(n[:len(q)], " ") == strings.Join(q, " ") {
		s += 0.5
	}
	return s
}

func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// checkMediaURL rejects anything a player should not be handed: only plain
// http(s) URLs pass, so third-party data cannot smuggle in player options
// ("--script=…") or other protocols.
func checkMediaURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("refusing media URL %q: not an http(s) URL", raw)
	}
	return u.String(), nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanDuration(secs float64) string {
	d := time.Duration(secs) * time.Second
	h, m := int(d.Hours()), int(d.Minutes())%60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}
