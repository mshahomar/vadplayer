package provider

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"

	"vadapav/internal/httpx"
)

// Archive searches the Internet Archive's moving-image collections: public
// domain and openly licensed feature films, TV episodes and serials.
// API: https://archive.org/developers/
type Archive struct {
	c    *httpx.Client
	Base string
}

func NewArchive(c *httpx.Client) *Archive { return &Archive{c: c, Base: "https://archive.org"} }

func (a *Archive) Name() string { return "archive" }

var luceneSpecial = strings.NewReplacer(
	`\`, `\\`, `+`, `\+`, `-`, `\-`, `!`, `\!`, `(`, `\(`, `)`, `\)`, `:`, `\:`,
	`^`, `\^`, `[`, `\[`, `]`, `\]`, `"`, `\"`, `{`, `\{`, `}`, `\}`, `~`, `\~`,
	`*`, `\*`, `?`, `\?`, `|`, `\|`, `&`, `\&`, `/`, `\/`,
)

func (a *Archive) Search(ctx context.Context, query string) ([]Entry, error) {
	q := fmt.Sprintf("title:(%s) AND mediatype:(movies) AND NOT access-restricted-item:(true)",
		luceneSpecial.Replace(query))
	v := url.Values{}
	v.Set("q", q)
	for _, f := range []string{"identifier", "title", "year"} {
		v.Add("fl[]", f)
	}
	v.Add("sort[]", "downloads desc")
	v.Set("rows", "40")
	v.Set("output", "json")

	var resp struct {
		Response struct {
			Docs []struct {
				Identifier string `json:"identifier"`
				Title      any    `json:"title"` // string, or occasionally a list
				Year       any    `json:"year"`  // number or string
			} `json:"docs"`
		} `json:"response"`
	}
	if err := a.c.GetJSON(ctx, a.Base+"/advancedsearch.php?"+v.Encode(), &resp); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(resp.Response.Docs))
	for _, d := range resp.Response.Docs {
		e := Entry{Provider: a.Name(), ID: d.Identifier, Name: firstString(d.Title), Dir: true}
		if e.Name == "" {
			e.Name = d.Identifier
		}
		if y := firstString(d.Year); y != "" {
			e.Info = y
		}
		out = append(out, e)
	}
	return out, nil
}

var videoExt = map[string]bool{
	".mp4": true, ".m4v": true, ".mkv": true, ".webm": true,
	".ogv": true, ".avi": true, ".mov": true, ".mpeg": true, ".mpg": true,
}

func (a *Archive) List(ctx context.Context, id string) (string, []Entry, error) {
	var resp struct {
		Metadata struct {
			Title any `json:"title"`
		} `json:"metadata"`
		Files []struct {
			Name   string `json:"name"`
			Format string `json:"format"`
			Size   string `json:"size"`
		} `json:"files"`
	}
	if err := a.c.GetJSON(ctx, a.Base+"/metadata/"+url.PathEscape(id), &resp); err != nil {
		return "", nil, err
	}
	title := firstString(resp.Metadata.Title)
	if title == "" {
		title = id
	}

	// Keep video files; drop low-bitrate "_512kb" derivatives when a full
	// copy of the same video exists.
	type file struct {
		name string
		size int64
	}
	var files []file
	full := false
	for _, f := range resp.Files {
		if !videoExt[strings.ToLower(path.Ext(f.Name))] {
			continue
		}
		size, _ := strconv.ParseInt(f.Size, 10, 64)
		files = append(files, file{f.Name, size})
		if !strings.Contains(strings.ToLower(f.Name), "_512kb") {
			full = true
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	var out []Entry
	for _, f := range files {
		if full && strings.Contains(strings.ToLower(f.name), "_512kb") {
			continue
		}
		e := Entry{Provider: a.Name(), ID: id + "/" + f.name, Name: f.name}
		if f.size > 0 {
			e.Info = humanBytes(f.size)
		}
		e.URL = a.downloadURL(id, f.name)
		out = append(out, e)
	}
	if len(out) == 0 {
		return title, nil, fmt.Errorf("%s has no downloadable video files (it may be stream-only or removed)", id)
	}
	return title, out, nil
}

func (a *Archive) Resolve(_ context.Context, e Entry) (string, error) {
	if e.URL != "" {
		return checkMediaURL(e.URL)
	}
	item, file, ok := strings.Cut(e.ID, "/")
	if !ok || file == "" {
		return "", fmt.Errorf("archive: %q is an item, not a file; list it first", e.ID)
	}
	return checkMediaURL(a.downloadURL(item, file))
}

func (a *Archive) downloadURL(item, file string) string {
	parts := strings.Split(file, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return a.Base + "/download/" + url.PathEscape(item) + "/" + strings.Join(parts, "/")
}

func firstString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.Itoa(int(t))
	case []any:
		if len(t) > 0 {
			return firstString(t[0])
		}
	}
	return ""
}
