package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"vadapav/internal/httpx"
)

// Vadapav is the original vadapav.mov directory index. Opt-in only: as of
// December 2026 its authoritative DNS (Cloudflare) has no A record, so every
// request fails until the site returns.
type Vadapav struct {
	c    *httpx.Client
	Base string
}

func NewVadapav() *Vadapav {
	// Its own client, because its transport falls back to Google DNS when the
	// local resolver fails or sinkholes the name (0.0.0.0), as filtering
	// resolvers such as Cloudflare 1.1.1.3 do.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = fallbackDial
	return &Vadapav{
		c:    httpx.New(httpx.Config{Default: httpx.Limit{RPS: 1, Burst: 2}, Transport: tr}),
		Base: "https://vadapav.mov",
	}
}

func (v *Vadapav) Name() string { return "vadapav" }

type vadaItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Dir      bool   `json:"dir"`
	MimeType string `json:"mimeType"`
}

// vadaBody accepts every response shape the API has used:
// {"items":[…]}, {"data":[…]}, {"data":{"name":…,"files":[…]}}.
type vadaBody struct {
	Name  string          `json:"name"`
	Items []vadaItem      `json:"items"`
	Data  json.RawMessage `json:"data"`
}

func (b vadaBody) entries(provider string) (string, []Entry) {
	name, items := b.Name, b.Items
	if len(items) == 0 && len(b.Data) > 0 {
		var arr []vadaItem
		if json.Unmarshal(b.Data, &arr) == nil {
			items = arr
		} else {
			var obj struct {
				Name  string     `json:"name"`
				Files []vadaItem `json:"files"`
				Items []vadaItem `json:"items"`
			}
			if json.Unmarshal(b.Data, &obj) == nil {
				items = append(obj.Files, obj.Items...)
				if name == "" {
					name = obj.Name
				}
			}
		}
	}
	out := make([]Entry, len(items))
	for i, it := range items {
		out[i] = Entry{
			Provider: provider, ID: it.ID, Name: it.Name,
			Dir: it.Dir || it.Type == "folder" || it.MimeType == "drive/folder",
		}
	}
	return name, out
}

func (v *Vadapav) Search(ctx context.Context, query string) ([]Entry, error) {
	if len([]rune(query)) < 4 {
		return nil, fmt.Errorf("vadapav needs at least 4 characters")
	}
	var b vadaBody
	if err := v.c.GetJSON(ctx, v.Base+"/api/s/"+url.PathEscape(query), &b); err != nil {
		return nil, err
	}
	_, e := b.entries(v.Name())
	return e, nil
}

func (v *Vadapav) List(ctx context.Context, id string) (string, []Entry, error) {
	var b vadaBody
	if err := v.c.GetJSON(ctx, v.Base+"/api/d/"+url.PathEscape(id), &b); err != nil {
		return "", nil, err
	}
	name, e := b.entries(v.Name())
	if name == "" {
		name = id
	}
	return name, e, nil
}

func (v *Vadapav) Resolve(_ context.Context, e Entry) (string, error) {
	return checkMediaURL(v.Base + "/f/" + url.PathEscape(e.ID))
}

var googleDNS = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "udp", "8.8.8.8:53")
	},
}

func fallbackDial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ips, err := net.DefaultResolver.LookupIPAddr(ctx, host); err == nil && len(ips) > 0 && !ips[0].IP.IsUnspecified() {
		return d.DialContext(ctx, network, addr)
	}
	ips, err := googleDNS.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("%s has no usable DNS address (system resolver and 8.8.8.8 both failed); the site appears to be offline", host)
	}
	for _, ip := range ips {
		if ip.IP.To4() != nil && !ip.IP.IsUnspecified() {
			return d.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		}
	}
	return nil, fmt.Errorf("%s has no usable IPv4 address", host)
}
