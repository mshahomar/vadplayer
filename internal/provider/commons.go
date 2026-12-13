package provider

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"vadapav/internal/httpx"
)

// Commons searches Wikimedia Commons for video files: public domain films,
// newsreels, cartoons and openly licensed TV.
// API: https://www.mediawiki.org/wiki/API:Search
type Commons struct {
	c    *httpx.Client
	Base string
}

func NewCommons(c *httpx.Client) *Commons {
	return &Commons{c: c, Base: "https://commons.wikimedia.org"}
}

func (m *Commons) Name() string { return "commons" }

type commonsPages struct {
	Query struct {
		Pages map[string]struct {
			Title     string `json:"title"`
			Index     int    `json:"index"`
			ImageInfo []struct {
				URL      string  `json:"url"`
				Mime     string  `json:"mime"`
				Size     int64   `json:"size"`
				Duration float64 `json:"duration"`
			} `json:"imageinfo"`
		} `json:"pages"`
	} `json:"query"`
}

func (m *Commons) Search(ctx context.Context, query string) ([]Entry, error) {
	v := url.Values{}
	v.Set("action", "query")
	v.Set("format", "json")
	v.Set("generator", "search")
	v.Set("gsrnamespace", "6") // File:
	v.Set("gsrsearch", query+" filetype:video")
	v.Set("gsrlimit", "30")
	v.Set("prop", "imageinfo")
	v.Set("iiprop", "url|mime|size")

	var resp commonsPages
	if err := m.c.GetJSON(ctx, m.Base+"/w/api.php?"+v.Encode(), &resp); err != nil {
		return nil, err
	}
	type ranked struct {
		idx int
		e   Entry
	}
	var rs []ranked
	for _, p := range resp.Query.Pages {
		if len(p.ImageInfo) == 0 || !strings.HasPrefix(p.ImageInfo[0].Mime, "video/") {
			continue
		}
		ii := p.ImageInfo[0]
		e := Entry{
			Provider: m.Name(),
			ID:       p.Title,
			Name:     strings.TrimPrefix(p.Title, "File:"),
			URL:      stripQuery(ii.URL),
		}
		var info []string
		if ii.Duration > 0 {
			info = append(info, humanDuration(ii.Duration))
		}
		if ii.Size > 0 {
			info = append(info, humanBytes(ii.Size))
		}
		e.Info = strings.Join(info, " · ")
		rs = append(rs, ranked{p.Index, e})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].idx < rs[j].idx }) // pages is a map
	out := make([]Entry, len(rs))
	for i, r := range rs {
		out[i] = r.e
	}
	return out, nil
}

func (m *Commons) List(context.Context, string) (string, []Entry, error) {
	return "", nil, fmt.Errorf("commons results are single files; play them directly")
}

func (m *Commons) Resolve(ctx context.Context, e Entry) (string, error) {
	if e.URL != "" {
		return checkMediaURL(e.URL)
	}
	v := url.Values{}
	v.Set("action", "query")
	v.Set("format", "json")
	v.Set("titles", e.ID)
	v.Set("prop", "imageinfo")
	v.Set("iiprop", "url|mime|size")
	var resp commonsPages
	if err := m.c.GetJSON(ctx, m.Base+"/w/api.php?"+v.Encode(), &resp); err != nil {
		return "", err
	}
	for _, p := range resp.Query.Pages {
		if len(p.ImageInfo) > 0 && p.ImageInfo[0].URL != "" {
			return checkMediaURL(stripQuery(p.ImageInfo[0].URL))
		}
	}
	return "", fmt.Errorf("commons: no file named %q", e.ID)
}

// stripQuery drops the utm_* tracking parameters Commons appends.
func stripQuery(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		u.RawQuery = ""
		return u.String()
	}
	return raw
}
