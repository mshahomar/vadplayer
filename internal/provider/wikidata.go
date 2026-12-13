package provider

import (
	"context"
	"encoding/json"
	"net/url"
	"unicode"

	"vadapav/internal/httpx"
)

// Wikidata finds a film or TV series by title in any language and returns
// its English, Japanese and Korean titles, so that 오발탄 also searches
// "Aimless Bullet" and "Seven Samurai" also searches 七人の侍.
// API: https://www.wikidata.org/w/api.php
type Wikidata struct {
	c    *httpx.Client
	Base string
}

func NewWikidata(c *httpx.Client) *Wikidata {
	return &Wikidata{c: c, Base: "https://www.wikidata.org"}
}

// mediaClasses are the "instance of" (P31) values accepted as a film or a
// series. Anything else (a novel, a person, a song) is ignored.
var mediaClasses = map[string]bool{
	"Q11424": true, "Q24869": true, "Q226730": true, "Q506240": true, // film, feature, silent, TV film
	"Q202866": true, "Q20650540": true, "Q24856": true, // animated film, anime film, film series
	"Q5398426": true, "Q1259759": true, "Q63952888": true, "Q526877": true, // TV series, miniseries, anime TV series, web series
	"Q581714": true, "Q117467246": true, "Q21191270": true, // animated series, animated TV series, TV series episode
	"Q1107": true, "Q220898": true, "Q100269041": true, // anime, OVA, anime TV series season
	"Q3464665": true, // TV series season
}

// Expand returns other-language titles for query (not including query
// itself), best first. Errors are swallowed: expansion is best-effort.
func (w *Wikidata) Expand(ctx context.Context, query string) []string {
	lang := queryLang(query)
	v := url.Values{}
	v.Set("action", "wbsearchentities")
	v.Set("search", query)
	v.Set("language", lang)
	v.Set("uselang", lang)
	v.Set("type", "item")
	v.Set("limit", "7")
	v.Set("format", "json")
	var found struct {
		Search []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Match struct {
				Text string `json:"text"`
			} `json:"match"`
		} `json:"search"`
	}
	if err := w.c.GetJSON(ctx, w.Base+"/w/api.php?"+v.Encode(), &found); err != nil {
		return nil
	}
	// Only items whose title or alias is the query itself: a prefix match
	// ("korean film" → "Korean Film Festival") would add unrelated titles.
	want := normalize(query)
	var ids []string
	for _, s := range found.Search {
		if want != "" && (normalize(s.Match.Text) == want || normalize(s.Label) == want) {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	// The search ranks by relevance; take the first film or series. Only its
	// "instance of" (P31) claims are fetched: an item's full claims can run
	// to megabytes.
	if len(ids) > 3 {
		ids = ids[:3]
	}
	for _, id := range ids {
		media, err := w.isMedia(ctx, id)
		if err != nil {
			return nil
		}
		if !media {
			continue
		}
		labels, err := w.labels(ctx, id)
		if err != nil {
			return nil
		}
		// Searching in English first gives the widest reach on these sites,
		// then the other language of the pair.
		order := []string{"en", "ja", "ko"}
		if lang == "en" {
			order = []string{"ja", "ko"}
		}
		var out []string
		seen := map[string]bool{normalize(query): true}
		for _, l := range order {
			lbl := labels[l]
			if lbl == "" || seen[normalize(lbl)] {
				continue
			}
			seen[normalize(lbl)] = true
			out = append(out, lbl)
		}
		return out
	}
	return nil
}

func (w *Wikidata) isMedia(ctx context.Context, id string) (bool, error) {
	v := url.Values{}
	v.Set("action", "wbgetclaims")
	v.Set("entity", id)
	v.Set("property", "P31")
	v.Set("props", "")
	v.Set("format", "json")
	var resp struct {
		Claims map[string][]struct {
			Mainsnak struct {
				Datavalue struct {
					Value json.RawMessage `json:"value"` // not always an item
				} `json:"datavalue"`
			} `json:"mainsnak"`
		} `json:"claims"`
	}
	if err := w.c.GetJSON(ctx, w.Base+"/w/api.php?"+v.Encode(), &resp); err != nil {
		return false, err
	}
	for _, c := range resp.Claims["P31"] {
		var item struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(c.Mainsnak.Datavalue.Value, &item) == nil && mediaClasses[item.ID] {
			return true, nil
		}
	}
	return false, nil
}

func (w *Wikidata) labels(ctx context.Context, id string) (map[string]string, error) {
	v := url.Values{}
	v.Set("action", "wbgetentities")
	v.Set("ids", id)
	v.Set("props", "labels")
	v.Set("languages", "en|ja|ko")
	v.Set("format", "json")
	var resp struct {
		Entities map[string]struct {
			Labels map[string]struct {
				Value string `json:"value"`
			} `json:"labels"`
		} `json:"entities"`
	}
	if err := w.c.GetJSON(ctx, w.Base+"/w/api.php?"+v.Encode(), &resp); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for l, lbl := range resp.Entities[id].Labels {
		out[l] = lbl.Value
	}
	return out, nil
}

// queryLang guesses the query's language from its script.
func queryLang(s string) string {
	han := false
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Hangul, r):
			return "ko"
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			return "ja"
		case unicode.Is(unicode.Han, r):
			han = true
		}
	}
	if han {
		return "ja" // kanji-only titles: Japanese is the likelier target here
	}
	return "en"
}
