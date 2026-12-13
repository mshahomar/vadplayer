package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"vadapav/internal/httpx"
)

type fake struct {
	name    string
	entries []Entry
	err     error
}

func (f fake) Name() string { return f.name }
func (f fake) Search(context.Context, string) ([]Entry, error) {
	return f.entries, f.err
}
func (f fake) List(context.Context, string) (string, []Entry, error) { return "", nil, nil }
func (f fake) Resolve(context.Context, Entry) (string, error)        { return "", nil }

func TestAggregatorMergesRanksAndKeepsPartialResults(t *testing.T) {
	a := &Aggregator{Providers: []Provider{
		fake{name: "a", entries: []Entry{{Provider: "a", Name: "Some Other Film"}, {Provider: "a", Name: "Nosferatu (1922)"}}},
		fake{name: "b", err: errors.New("boom")},
		fake{name: "c", entries: []Entry{{Provider: "c", Name: "nosferatu"}}},
	}}
	r := a.Search(context.Background(), "Nosferatu")
	if len(r.Entries) != 3 {
		t.Fatalf("entries = %d", len(r.Entries))
	}
	// Equal scores: c's top hit (pos 0) beats a's second item (pos 1).
	if r.Entries[0].Provider != "c" || r.Entries[1].Name != "Nosferatu (1922)" || r.Entries[2].Name != "Some Other Film" {
		t.Fatalf("bad ranking: %+v", r.Entries)
	}
	if r.Errors["b"] == nil || len(r.Errors) != 1 {
		t.Fatalf("errors = %v", r.Errors)
	}
}

func TestArchiveListDropsLowBitrateDuplicates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"title":"Night"},"files":[
			{"name":"Night.mp4","size":"1048576"},
			{"name":"Night_512kb.mp4"},
			{"name":"Night.jpg"},
			{"name":"sub dir/Ep 1.mkv"}]}`))
	}))
	defer srv.Close()
	a := &Archive{c: httpx.New(httpx.Config{}), Base: srv.URL}
	title, es, err := a.List(context.Background(), "night")
	if err != nil {
		t.Fatal(err)
	}
	if title != "Night" || len(es) != 2 {
		t.Fatalf("title=%q entries=%+v", title, es)
	}
	if es[1].URL != srv.URL+"/download/night/sub%20dir/Ep%201.mkv" {
		t.Fatalf("url = %s", es[1].URL)
	}
}

func TestVadapavParsesAllShapes(t *testing.T) {
	for _, body := range []string{
		`{"items":[{"id":"1","name":"x","type":"folder"}]}`,
		`{"data":[{"id":"1","name":"x","dir":true}]}`,
		`{"data":{"name":"root","files":[{"id":"1","name":"x","dir":true}]}}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(body))
		}))
		v := &Vadapav{c: httpx.New(httpx.Config{}), Base: srv.URL}
		_, es, err := v.List(context.Background(), "1")
		srv.Close()
		if err != nil || len(es) != 1 || !es[0].Dir {
			t.Fatalf("%s: entries=%+v err=%v", body, es, err)
		}
	}
}

func TestValidHostAndMediaURL(t *testing.T) {
	for h, want := range map[string]bool{
		"peertube.example.org": true, "tube.example.org:8443": true,
		"127.0.0.1": false, "localhost": false, "169.254.169.254": false,
		"evil.org/../x": false, "": false, "printer.local": false,
	} {
		if got := validHost(h); got != want {
			t.Errorf("validHost(%q) = %v", h, got)
		}
	}
	for u, ok := range map[string]bool{
		"https://a.org/x.mp4": true, "--script=/tmp/x.lua": false,
		"file:///etc/passwd": false, "ytdl://x": false,
	} {
		if _, err := checkMediaURL(u); (err == nil) != ok {
			t.Errorf("checkMediaURL(%q) err=%v", u, err)
		}
	}
}
