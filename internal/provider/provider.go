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

	"golang.org/x/text/width"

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

// Default is the HTTP-only provider set, always available.
var Default = []string{"archive", "commons", "peertube"}

// DefaultNames is Default plus the Korean and Japanese YouTube channel
// providers when yt-dlp is installed (they need it to search and play).
func DefaultNames() []string {
	names := append([]string{}, Default...)
	if YtDlpInstalled() {
		names = append(names, "korean", "japanese")
	}
	return names
}

// New builds the named providers, sharing c so that rate limits are per host.
func New(names []string, c *httpx.Client) ([]Provider, error) {
	var out []Provider
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(strings.ToLower(n))
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		switch n {
		case "archive":
			out = append(out, NewArchive(c))
		case "commons":
			out = append(out, NewCommons(c))
		case "peertube":
			out = append(out, NewPeerTube(c))
		case "korean":
			out = append(out, NewKorean())
		case "japanese":
			out = append(out, NewJapanese())
		case "vadapav":
			out = append(out, NewVadapav())
		default:
			return nil, fmt.Errorf("unknown provider %q (have: archive, commons, peertube, korean, japanese, vadapav)", n)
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
	"www.wikidata.org":      {RPS: 2, Burst: 2},
	"sepiasearch.org":       {RPS: 1, Burst: 2},
}

// Results is a merged search across providers. A provider that failed is in
// Errors; the others' results are still returned.
type Results struct {
	Entries []Entry
	Errors  map[string]error
	Queries []string // the query, then any other-language titles also searched
}

// Expander suggests other titles for a query, such as translations.
type Expander interface {
	Expand(ctx context.Context, query string) []string
}

// queryCapper is implemented by providers for which each query is costly.
type queryCapper interface{ MaxQueries() int }

// Aggregator searches all its providers concurrently.
type Aggregator struct {
	Providers []Provider
	Expander  Expander      // optional; adds other-language titles
	Timeout   time.Duration // per provider; default 25s
	// MaxQueries is the most titles searched, the query included; default 3.
	MaxQueries int
}

func (a *Aggregator) Get(name string) (Provider, bool) {
	for _, p := range a.Providers {
		if p.Name() == name {
			return p, true
		}
	}
	return nil, false
}

// Search queries every provider in parallel, with the query and any
// other-language titles the Expander finds, and ranks the merged results by
// how well each title matches any of them.
func (a *Aggregator) Search(ctx context.Context, query string) Results {
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	maxQ := a.MaxQueries
	if maxQ <= 0 {
		maxQ = 3
	}
	queries := []string{query}
	if a.Expander != nil && maxQ > 1 {
		ectx, cancel := context.WithTimeout(ctx, 8*time.Second)
		for _, v := range a.Expander.Expand(ectx, query) {
			if len(queries) < maxQ {
				queries = append(queries, v)
			}
		}
		cancel()
	}

	type res struct {
		provider int
		query    int
		entries  []Entry
		err      error
	}
	var jobs int
	ch := make(chan res, len(a.Providers)*len(queries))
	var wg sync.WaitGroup
	for pi, p := range a.Providers {
		n := len(queries)
		if c, ok := p.(queryCapper); ok && c.MaxQueries() < n {
			n = c.MaxQueries()
		}
		for qi := 0; qi < n; qi++ {
			jobs++
			wg.Add(1)
			go func(pi, qi int, p Provider) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				e, err := p.Search(ctx, queries[qi])
				ch <- res{pi, qi, e, err}
			}(pi, qi, p)
		}
	}
	wg.Wait()
	close(ch)

	// Collect per provider, in query order, so that errors and positions do
	// not depend on which goroutine finished first.
	byProvider := make([][]res, len(a.Providers))
	for r := range ch {
		byProvider[r.provider] = append(byProvider[r.provider], r)
	}

	type ranked struct {
		e     Entry
		score float64
		pos   int // position in its provider's own ranking
		order int // provider order
	}
	qtoks := make([][]string, len(queries))
	for i, q := range queries {
		qtoks[i] = tokens(q)
	}
	strict := hasCJK(query) // CJK searches upstream are fuzzy; drop non-matches
	out := Results{Errors: map[string]error{}, Queries: queries}
	var all []ranked
	for pi, rs := range byProvider {
		sort.Slice(rs, func(i, j int) bool { return rs[i].query < rs[j].query })
		seen := map[string]bool{}
		for _, r := range rs {
			if r.err != nil {
				// The user's own query failing is reported, even if a
				// translated title found something. Variants are best-effort.
				if r.query == 0 {
					out.Errors[a.Providers[pi].Name()] = r.err
				}
				continue
			}
			for i, e := range r.entries {
				// The same item found by two title variants counts once.
				if e.ID != "" {
					if seen[e.ID] {
						continue
					}
					seen[e.ID] = true
				}
				best := 0.0
				for _, q := range qtoks {
					if s := score(q, e.Name); s > best {
						best = s
					}
				}
				if strict && best == 0 {
					continue
				}
				all = append(all, ranked{e, best, i, pi})
			}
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
		return a.order < b.order
	})
	out.Entries = make([]Entry, len(all))
	for i, r := range all {
		out.Entries[i] = r.e
	}
	return out
}

// score is the share of query tokens found in name, with a bonus when the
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

// tokens splits s into lower-case words. Chinese, Japanese and Korean text
// is often written without spaces, so runs of those scripts become
// overlapping character pairs: 七人の侍 → 七人 人の の侍. Full-width
// letters and digits are folded to ASCII first.
func tokens(s string) []string {
	s = strings.ToLower(width.Fold.String(s))
	var out []string
	var word, cjk []rune
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, string(word))
			word = word[:0]
		}
	}
	flushCJK := func() {
		switch {
		case len(cjk) == 1:
			out = append(out, string(cjk))
		case len(cjk) > 1:
			for i := 0; i+1 < len(cjk); i++ {
				out = append(out, string(cjk[i:i+2]))
			}
		}
		cjk = cjk[:0]
	}
	for _, r := range s {
		switch {
		case isCJK(r):
			flushWord()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushCJK()
			word = append(word, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return out
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		r == 'ー' || r == '々' // prolonged sound mark and iteration mark (script Common)
}

func hasCJK(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}

// normalize is a comparison key for titles: tokens, without a leading
// English article.
func normalize(s string) string {
	t := tokens(s)
	if len(t) > 1 && (t[0] == "the" || t[0] == "a" || t[0] == "an") {
		t = t[1:]
	}
	return strings.Join(t, " ")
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
