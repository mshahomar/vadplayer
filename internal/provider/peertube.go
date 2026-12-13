package provider

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"vadapav/internal/httpx"
)

// PeerTube searches the federated PeerTube network through SepiaSearch, the
// index run by Framasoft, then resolves playback on the hosting instance.
// API: https://docs.joinpeertube.org/api-rest-reference.html
type PeerTube struct {
	c    *httpx.Client
	Base string
	// MinDuration in seconds filters out clips, keeping episodes and films.
	MinDuration int
	// Scheme for instance URLs; "https" except in tests.
	Scheme string
}

func NewPeerTube(c *httpx.Client) *PeerTube {
	return &PeerTube{c: c, Base: "https://sepiasearch.org", MinDuration: 900, Scheme: "https"}
}

func (p *PeerTube) Name() string { return "peertube" }

func (p *PeerTube) Search(ctx context.Context, query string) ([]Entry, error) {
	v := url.Values{}
	v.Set("search", query)
	v.Set("count", "30")
	v.Set("nsfw", "false")
	v.Set("isLive", "false")
	v.Set("sort", "-match")
	if p.MinDuration > 0 {
		v.Set("durationMin", strconv.Itoa(p.MinDuration))
	}
	var resp struct {
		Data []struct {
			UUID     string  `json:"uuid"`
			Name     string  `json:"name"`
			Duration float64 `json:"duration"`
			Account  struct {
				Host string `json:"host"`
			} `json:"account"`
			Channel struct {
				Host string `json:"host"`
			} `json:"channel"`
		} `json:"data"`
	}
	if err := p.c.GetJSON(ctx, p.Base+"/api/v1/search/videos?"+v.Encode(), &resp); err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(resp.Data))
	for _, d := range resp.Data {
		host := d.Channel.Host
		if host == "" {
			host = d.Account.Host
		}
		if !validHost(host) || d.UUID == "" {
			continue
		}
		out = append(out, Entry{
			Provider: p.Name(),
			ID:       host + "/" + d.UUID,
			Name:     d.Name,
			Info:     humanDuration(d.Duration) + " · " + host,
		})
	}
	return out, nil
}

func (p *PeerTube) List(context.Context, string) (string, []Entry, error) {
	return "", nil, fmt.Errorf("peertube results are single videos; play them directly")
}

// Resolve asks the hosting instance for the video's HLS playlist, or failing
// that its highest-resolution file. Both play in mpv and ffplay.
func (p *PeerTube) Resolve(ctx context.Context, e Entry) (string, error) {
	host, id, ok := strings.Cut(e.ID, "/")
	if !ok || !validHost(host) || id == "" {
		return "", fmt.Errorf("peertube: bad id %q (want host/uuid)", e.ID)
	}
	type file struct {
		FileURL    string `json:"fileUrl"`
		Resolution struct {
			ID int `json:"id"`
		} `json:"resolution"`
	}
	var v struct {
		Files              []file `json:"files"`
		StreamingPlaylists []struct {
			PlaylistURL string `json:"playlistUrl"`
			Files       []file `json:"files"`
		} `json:"streamingPlaylists"`
	}
	u := p.Scheme + "://" + host + "/api/v1/videos/" + url.PathEscape(id)
	if err := p.c.GetJSON(ctx, u, &v); err != nil {
		return "", err
	}
	for _, sp := range v.StreamingPlaylists {
		if sp.PlaylistURL != "" {
			return checkMediaURL(sp.PlaylistURL)
		}
	}
	files := v.Files
	for _, sp := range v.StreamingPlaylists {
		files = append(files, sp.Files...)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Resolution.ID > files[j].Resolution.ID })
	for _, f := range files {
		if f.FileURL != "" {
			return checkMediaURL(f.FileURL)
		}
	}
	return "", fmt.Errorf("peertube: %s has no playable files", e.ID)
}

var hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?$`)

// validHost accepts public DNS names only. Hosts come from a third-party
// index, so IP literals (localhost, LAN, cloud metadata) are refused.
func validHost(h string) bool {
	h = strings.ToLower(h)
	if !hostRe.MatchString(h) {
		return false
	}
	name := h
	if hn, _, err := net.SplitHostPort(h); err == nil {
		name = hn
	}
	return net.ParseIP(name) == nil && name != "localhost" && !strings.HasSuffix(name, ".local")
}
