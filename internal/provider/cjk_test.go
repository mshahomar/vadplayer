package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"vadapav/internal/httpx"
)

func TestTokens(t *testing.T) {
	for in, want := range map[string][]string{
		"Night of the Living Dead (1968)": {"night", "of", "the", "living", "dead", "1968"},
		"七人の侍":                            {"七人", "人の", "の侍"},
		"(1950 日本) 羅生門":                   {"1950", "日本", "羅生", "生門"},
		"오발탄(1961)":                       {"오발", "발탄", "1961"},
		"Ｒａｓｈｏｍｏｎ":                        {"rashomon"},
		"門":                               {"門"},
		"スーパー戦隊":                          {"スー", "ーパ", "パー", "ー戦", "戦隊"},
	} {
		if got := tokens(in); !reflect.DeepEqual(got, want) {
			t.Errorf("tokens(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScoreCJK(t *testing.T) {
	q := tokens("羅生門")
	if s := score(q, "賢首禪苑 體佛法師 般若波羅蜜多心經01"); s != 0 {
		t.Errorf("unrelated title scored %v", s)
	}
	if s := score(q, "(1950 日本) 羅生門"); s != 1 {
		t.Errorf("match scored %v, want 1", s)
	}
	if s := score(q, "羅生門 (1950)"); s != 1.5 {
		t.Errorf("prefix match scored %v, want 1.5", s)
	}
}

func TestQueryLang(t *testing.T) {
	for q, want := range map[string]string{"오발탄": "ko", "七人の侍": "ja", "羅生門": "ja", "Seven Samurai": "en", "ドラマ": "ja"} {
		if got := queryLang(q); got != want {
			t.Errorf("queryLang(%q) = %s, want %s", q, got, want)
		}
	}
}

type staticExpander []string

func (s staticExpander) Expand(context.Context, string) []string { return s }

// recorder returns canned results per query and records what it was asked.
type recorder struct {
	name    string
	byQuery map[string][]Entry
	errs    map[string]error
	max     int
	mu      sync.Mutex
	asked   []string
}

func (r *recorder) Name() string { return r.name }
func (r *recorder) Search(_ context.Context, q string) ([]Entry, error) {
	r.mu.Lock()
	r.asked = append(r.asked, q)
	r.mu.Unlock()
	return r.byQuery[q], r.errs[q]
}
func (r *recorder) List(context.Context, string) (string, []Entry, error) { return "", nil, nil }
func (r *recorder) Resolve(context.Context, Entry) (string, error)        { return "", nil }

type cappedRecorder struct{ *recorder }

func (c cappedRecorder) MaxQueries() int { return c.max }

func TestAggregatorExpandsDedupesAndFiltersCJK(t *testing.T) {
	arch := &recorder{name: "archive", byQuery: map[string][]Entry{
		"오발탄":                {{Provider: "archive", ID: "x", Name: "서예지 갑질 의혹 / SBS"}},
		"The Aimless Bullet": {{Provider: "archive", ID: "ab", Name: "Aimless Bullet (1961)"}},
		"誤発弾":                {{Provider: "archive", ID: "ab", Name: "Aimless Bullet (1961)"}},
	}}
	yt := cappedRecorder{&recorder{name: "korean", max: 2, byQuery: map[string][]Entry{
		"오발탄": {{Provider: "korean", ID: "v:1", Name: "Aimless Bullet ( Obaltan )(1961) Restoration"},
			{Provider: "korean", ID: "v:2", Name: "한국고전영화 오발탄(1961) 60년대 서울"}},
	}}}
	a := &Aggregator{
		Providers: []Provider{arch, yt},
		Expander:  staticExpander{"The Aimless Bullet", "誤発弾", "4th-variant-is-capped"},
	}
	r := a.Search(context.Background(), "오발탄")

	if want := []string{"오발탄", "The Aimless Bullet", "誤発弾"}; !reflect.DeepEqual(r.Queries, want) {
		t.Fatalf("queries = %q", r.Queries)
	}
	if len(arch.asked) != 3 || len(yt.asked) != 2 {
		t.Fatalf("archive asked %q, korean asked %q (cap 2)", arch.asked, yt.asked)
	}
	var ids []string
	for _, e := range r.Entries {
		ids = append(ids, e.Provider+":"+e.ID)
	}
	// archive:x matches no query and is dropped; ab is deduped across variants.
	for _, want := range []string{"archive:ab", "korean:v:1", "korean:v:2"} {
		if !strings.Contains(strings.Join(ids, ","), want) {
			t.Errorf("missing %s in %v", want, ids)
		}
	}
	if len(ids) != 3 {
		t.Errorf("entries = %v, want 3", ids)
	}
}

func TestAggregatorLatinKeepsZeroScoreResults(t *testing.T) {
	p := &recorder{name: "a", byQuery: map[string][]Entry{
		"nosferatu": {{Provider: "a", ID: "1", Name: "Eine Symphonie des Grauens"}},
	}}
	r := (&Aggregator{Providers: []Provider{p}, Expander: staticExpander{"ノスフェラトゥ"}}).Search(context.Background(), "nosferatu")
	if len(r.Entries) != 1 {
		t.Fatalf("Latin query lost a result: %+v", r.Entries)
	}
}

func TestAggregatorReportsOriginalQueryFailure(t *testing.T) {
	// The user's query failed but a translation found something: keep the
	// result and still report the failure.
	p := &recorder{name: "a",
		byQuery: map[string][]Entry{"alt": {{Provider: "a", ID: "1", Name: "alt"}}},
		errs:    map[string]error{"orig": errors.New("boom")},
	}
	r := (&Aggregator{Providers: []Provider{p}, Expander: staticExpander{"alt"}}).Search(context.Background(), "orig")
	if r.Errors["a"] == nil || r.Errors["a"].Error() != "boom" || len(r.Entries) != 1 {
		t.Fatalf("errors=%v entries=%v", r.Errors, r.Entries)
	}
	// Only a translation failed: silent, expansion is best-effort.
	q := &recorder{name: "b",
		byQuery: map[string][]Entry{"orig": {{Provider: "b", ID: "1", Name: "orig"}}},
		errs:    map[string]error{"alt": errors.New("y")},
	}
	r = (&Aggregator{Providers: []Provider{q}, Expander: staticExpander{"alt"}}).Search(context.Background(), "orig")
	if len(r.Errors) != 0 || len(r.Entries) != 1 {
		t.Fatalf("errors=%v entries=%v", r.Errors, r.Entries)
	}
}

func TestAggregatorWithoutExpanderSearchesOnce(t *testing.T) {
	p := &recorder{name: "a"}
	r := (&Aggregator{Providers: []Provider{p}}).Search(context.Background(), "q")
	if len(p.asked) != 1 || !reflect.DeepEqual(r.Queries, []string{"q"}) {
		t.Fatalf("asked %q queries %q", p.asked, r.Queries)
	}
}

// ── YouTube ─────────────────────────────────────────────────────────────────

func fakeYT(name string, ch []Channel, run func(args []string) ([]byte, []byte, error)) *YouTube {
	y := newYouTube(name, ch)
	y.run = func(_ context.Context, args ...string) ([]byte, []byte, error) { return run(args) }
	y.sleep = func(context.Context, time.Duration) error { return nil }
	return y
}

const ytSearchJSON = `{"entries":[
 {"_type":"url","ie_key":"Youtube","id":"LfxIfK8ThFc","url":"https://www.youtube.com/watch?v=LfxIfK8ThFc","title":"Aimless Bullet (1961)","duration":6440},
 {"_type":"url","ie_key":"Youtube","id":"m2GFwmkxBcc","url":"https://www.youtube.com/shorts/m2GFwmkxBcc","title":"short","duration":30},
 {"_type":"url","ie_key":"Youtube","id":"Xwkug_KZIPc","url":"https://www.youtube.com/watch?v=Xwkug_KZIPc","title":"clip","duration":120},
 {"_type":"url","ie_key":"Youtube","id":"aaaaaaaaaaa","title":"unknown length"},
 {"_type":"url","ie_key":"YoutubeTab","id":"PLwLSw1_eDZl10YPPR7qDsVf10wZfYnIMK","title":"Frieren [English Sub]"},
 {"_type":"url","ie_key":"Youtube","id":"--exec=bad","title":"bad id","duration":9999}
]}`

func TestYouTubeSearchFiltersAndValidates(t *testing.T) {
	var argsSeen []string
	y := fakeYT("korean", []Channel{{"UCx", "KOFA"}}, func(args []string) ([]byte, []byte, error) {
		argsSeen = args
		return []byte(ytSearchJSON), nil, nil
	})
	es, err := y.Search(context.Background(), "오발탄 & co")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range es {
		got = append(got, e.ID)
	}
	want := []string{"v:LfxIfK8ThFc", "v:aaaaaaaaaaa", "pl:PLwLSw1_eDZl10YPPR7qDsVf10wZfYnIMK"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ids = %q, want %q", got, want)
	}
	if !es[2].Dir || es[0].Dir || es[0].URL != "https://www.youtube.com/watch?v=LfxIfK8ThFc" || es[0].Info != "1h47m · KOFA" {
		t.Fatalf("entries = %+v", es)
	}
	last := argsSeen[len(argsSeen)-1]
	if argsSeen[len(argsSeen)-2] != "--" || last != "https://www.youtube.com/channel/UCx/search?query=%EC%98%A4%EB%B0%9C%ED%83%84+%26+co" {
		t.Fatalf("args = %q", argsSeen)
	}
}

func TestYouTubeInterleavesAndToleratesChannelFailure(t *testing.T) {
	y := fakeYT("japanese", []Channel{{"UCa", "A"}, {"UCb", "B"}, {"UCc", "C"}}, func(args []string) ([]byte, []byte, error) {
		u := args[len(args)-1]
		switch {
		case strings.Contains(u, "/UCa/"):
			return []byte(`{"entries":[{"ie_key":"Youtube","id":"aaaaaaaaaa1","title":"a1"},{"ie_key":"Youtube","id":"aaaaaaaaaa2","title":"a2"}]}`), nil, nil
		case strings.Contains(u, "/UCb/"):
			return []byte(`{"entries":[{"ie_key":"Youtube","id":"bbbbbbbbbb1","title":"b1"}]}`), nil, nil
		}
		return nil, []byte("ERROR: [youtube:tab] This channel does not exist."), errors.New("exit status 1")
	})
	es, err := y.Search(context.Background(), "x")
	if err != nil {
		t.Fatalf("one failed channel should not fail the search: %v", err)
	}
	var got []string
	for _, e := range es {
		got = append(got, e.Name)
	}
	if !reflect.DeepEqual(got, []string{"a1", "b1", "a2"}) {
		t.Fatalf("order = %q", got)
	}
}

func TestYouTubeAllChannelsFail(t *testing.T) {
	y := fakeYT("korean", []Channel{{"UCa", "A"}}, func([]string) ([]byte, []byte, error) {
		return nil, []byte("WARNING: x\nERROR: [youtube] Sign in to confirm you're not a bot"), errors.New("exit status 1")
	})
	_, err := y.Search(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "Sign in to confirm") {
		t.Fatalf("err = %v", err)
	}
}

func TestYouTubeRetries429(t *testing.T) {
	calls := 0
	y := fakeYT("korean", []Channel{{"UCa", "A"}}, func([]string) ([]byte, []byte, error) {
		calls++
		if calls < 3 {
			return nil, []byte("ERROR: Unable to download API page: HTTP Error 429: Too Many Requests"), errors.New("exit status 1")
		}
		return []byte(`{"entries":[{"ie_key":"Youtube","id":"aaaaaaaaaa1","title":"ok"}]}`), nil, nil
	})
	es, err := y.Search(context.Background(), "x")
	if err != nil || len(es) != 1 || calls != 3 {
		t.Fatalf("calls=%d es=%v err=%v", calls, es, err)
	}
}

func TestYouTubeListAndResolve(t *testing.T) {
	y := fakeYT("japanese", nil, func(args []string) ([]byte, []byte, error) {
		if args[len(args)-1] != "https://www.youtube.com/playlist?list=PLwLSw1_eDZl10YPPR7qDsVf10wZfYnIMK" {
			t.Errorf("url = %s", args[len(args)-1])
		}
		// Playlist items keep even short durations: every episode is wanted.
		return []byte(`{"title":"Frieren","entries":[{"ie_key":"Youtube","id":"aaaaaaaaaa1","title":"Ep 1","duration":120}]}`), nil, nil
	})
	name, es, err := y.List(context.Background(), "pl:PLwLSw1_eDZl10YPPR7qDsVf10wZfYnIMK")
	if err != nil || name != "Frieren" || len(es) != 1 {
		t.Fatalf("name=%q es=%v err=%v", name, es, err)
	}
	if _, _, err := y.List(context.Background(), "v:aaaaaaaaaa1"); err == nil {
		t.Error("listing a video should fail")
	}
	u, err := y.Resolve(context.Background(), Entry{ID: "v:aaaaaaaaaa1"})
	if err != nil || u != "https://www.youtube.com/watch?v=aaaaaaaaaa1" {
		t.Fatalf("u=%q err=%v", u, err)
	}
	for _, bad := range []string{"aaaaaaaaaa1", "v:--exec=x", "pl:PLwLSw1_eDZl10YPPR7qDsVf10wZfYnIMK"} {
		if _, err := y.Resolve(context.Background(), Entry{ID: bad}); err == nil {
			t.Errorf("Resolve(%q) should fail", bad)
		}
	}
}

func TestNewDedupesAndKnowsYouTubeProviders(t *testing.T) {
	ps, err := New([]string{"archive", " Korean", "japanese", "archive"}, httpx.New(httpx.Config{}))
	if err != nil || len(ps) != 3 || ps[1].Name() != "korean" || ps[2].Name() != "japanese" {
		t.Fatalf("ps=%v err=%v", ps, err)
	}
	if _, err := New([]string{"netflix"}, nil); err == nil {
		t.Fatal("unknown provider should fail")
	}
}

// ── Wikidata ────────────────────────────────────────────────────────────────

func TestWikidataExpand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "wbsearchentities":
			switch r.URL.Query().Get("search") {
			case "광개토태왕":
				if r.URL.Query().Get("language") != "ko" {
					t.Errorf("language = %s", r.URL.Query().Get("language"))
				}
				w.Write([]byte(`{"search":[
					{"id":"Q1","label":"광개토왕","match":{"text":"광개토태왕"}},
					{"id":"Q2","label":"광개토태왕","match":{"text":"광개토태왕"}},
					{"id":"Q3","label":"광개토태왕릉비","match":{"text":"광개토태왕릉비"}}]}`))
			case "korean film":
				w.Write([]byte(`{"search":[{"id":"Q9","label":"Korean Film Festival","match":{"text":"Korean Film Festival"}}]}`))
			}
		case "wbgetclaims":
			if r.URL.Query().Get("property") != "P31" {
				t.Errorf("property = %s", r.URL.Query().Get("property"))
			}
			switch r.URL.Query().Get("entity") {
			case "Q1": // a person; a string-valued snak must not break decoding
				w.Write([]byte(`{"claims":{"P31":[{"mainsnak":{"datavalue":{"value":"odd string"}}},{"mainsnak":{"datavalue":{"value":{"id":"Q5"}}}}]}}`))
			case "Q2":
				w.Write([]byte(`{"claims":{"P31":[{"mainsnak":{"datavalue":{"value":{"id":"Q5398426"}}}}]}}`))
			default:
				t.Errorf("claims asked for non-exact hit %s", r.URL.Query().Get("entity"))
			}
		case "wbgetentities":
			if ids := r.URL.Query().Get("ids"); ids != "Q2" {
				t.Errorf("labels asked for %s, want only the media item Q2", ids)
			}
			w.Write([]byte(`{"entities":{"Q2":{"labels":{"en":{"value":"Gwanggaeto, The Great Conqueror"},"ja":{"value":"広開土太王"},"ko":{"value":"광개토태왕"}}}}}`))
		}
	}))
	defer srv.Close()
	wd := &Wikidata{c: httpx.New(httpx.Config{}), Base: srv.URL}

	got := wd.Expand(context.Background(), "광개토태왕")
	if want := []string{"Gwanggaeto, The Great Conqueror", "広開土太王"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q (person skipped, query not repeated)", got, want)
	}
	if got := wd.Expand(context.Background(), "korean film"); got != nil {
		t.Fatalf("prefix-only match expanded to %q", got)
	}
}

func TestWikidataFailureIsSilent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	wd := &Wikidata{c: httpx.New(httpx.Config{}), Base: srv.URL}
	if got := wd.Expand(context.Background(), "七人の侍"); got != nil {
		t.Fatalf("got %q", got)
	}
}
