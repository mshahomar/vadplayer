package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Channel is an official YouTube channel that publishes full films or
// episodes for free.
type Channel struct {
	ID   string // UC… channel id; stable, unlike @handles
	Name string
}

// KoreanChannels are run by the rights holders. Verified December 2026.
// Note: @MBCdrama is MBC Group (Middle East), not Korea's MBC; do not add it.
var KoreanChannels = []Channel{
	{"UCvH6u_Qzn5RQdz9W198umDw", "Korean Film Archive"}, // classic films, restored, subtitled
	{"UC5BMQOsAB8hKUyHu9KI6yig", "KBS WORLD TV"},        // full drama episodes, subtitled
	{"UChpjIaEgwtDZtmWEkzFulSA", "KBS Drama"},           // older full dramas, Korean only
}

// JapaneseChannels are run by the rights holders or their licensed
// distributors. Muse Asia and Ani-One Asia are region-locked to Asia.
var JapaneseChannels = []Channel{
	{"UCUXc-JwLAU7ktxtLsJNnwqA", "東映シアターオンライン (Toei)"},  // live-action TV and films
	{"UCejtUitnpnf8Be-v5NuDSLw", "GUNDAM CHANNEL INTL"}, // Gundam series episodes
	{"UCGbshtvS9t-8CW11W7TooQg", "Muse Asia"},           // licensed anime
	{"UC0wNSTMWIL3qaorLx0jie6A", "Ani-One Asia"},        // licensed anime
}

// Everything that talks to YouTube shares one budget: yt-dlp makes one or
// two requests per call, and YouTube throttles by IP.
var (
	ytLimiter = rate.NewLimiter(2, 4)
	ytSlots   = make(chan struct{}, 4)
)

// YouTube searches a fixed list of official channels through yt-dlp, which
// mpv also uses to play the results. No API key is needed.
type YouTube struct {
	name      string
	channels  []Channel
	MinLength float64 // seconds; drops trailers, clips and Shorts
	run       func(ctx context.Context, args ...string) (stdout, stderr []byte, err error)
	sleep     func(context.Context, time.Duration) error
}

func NewKorean() *YouTube   { return newYouTube("korean", KoreanChannels) }
func NewJapanese() *YouTube { return newYouTube("japanese", JapaneseChannels) }

func newYouTube(name string, ch []Channel) *YouTube {
	return &YouTube{name: name, channels: ch, MinLength: 600, run: runYtDlp, sleep: sleepCtx}
}

func (y *YouTube) Name() string { return y.name }

// MaxQueries caps how many title variants are searched: each one costs a
// yt-dlp call per channel.
func (y *YouTube) MaxQueries() int { return 2 }

// YtDlpInstalled reports whether the yt-dlp binary is on PATH.
func YtDlpInstalled() bool {
	_, err := exec.LookPath("yt-dlp")
	return err == nil
}

type ytEntry struct {
	Type     string   `json:"_type"`
	IEKey    string   `json:"ie_key"`
	ID       string   `json:"id"`
	URL      string   `json:"url"`
	Title    string   `json:"title"`
	Duration *float64 `json:"duration"`
}

type ytPlaylist struct {
	Title   string    `json:"title"`
	Entries []ytEntry `json:"entries"`
}

var (
	ytVideoID    = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	ytPlaylistID = regexp.MustCompile(`^[A-Za-z0-9_-]{10,64}$`)
)

func (y *YouTube) Search(ctx context.Context, query string) ([]Entry, error) {
	type res struct {
		entries []Entry
		err     error
	}
	results := make([]res, len(y.channels))
	var wg sync.WaitGroup
	for i, ch := range y.channels {
		wg.Add(1)
		go func(i int, ch Channel) {
			defer wg.Done()
			u := "https://www.youtube.com/channel/" + ch.ID + "/search?query=" + url.QueryEscape(query)
			var pl ytPlaylist
			if err := y.fetch(ctx, u, 15, &pl); err != nil {
				results[i].err = fmt.Errorf("%s: %w", ch.Name, err)
				return
			}
			results[i].entries = y.convert(pl.Entries, ch.Name, y.MinLength)
		}(i, ch)
	}
	wg.Wait()

	// Interleave channels so a prolific one does not bury the rest.
	var out []Entry
	var errs []error
	for row := 0; ; row++ {
		more := false
		for _, r := range results {
			if row < len(r.entries) {
				out = append(out, r.entries[row])
				more = true
			}
		}
		if !more {
			break
		}
	}
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
		}
	}
	if len(errs) == len(y.channels) {
		return nil, errors.Join(errs...)
	}
	return out, nil // some channels may have failed; the rest still count
}

func (y *YouTube) List(ctx context.Context, id string) (string, []Entry, error) {
	pid, ok := strings.CutPrefix(id, "pl:")
	if !ok || !ytPlaylistID.MatchString(pid) {
		return "", nil, fmt.Errorf("%s: %q is a video, not a playlist; play it directly", y.name, id)
	}
	var pl ytPlaylist
	if err := y.fetch(ctx, "https://www.youtube.com/playlist?list="+pid, 500, &pl); err != nil {
		return "", nil, err
	}
	entries := y.convert(pl.Entries, "", 0) // every item in a series playlist is wanted
	if len(entries) == 0 {
		return pl.Title, nil, fmt.Errorf("playlist %q has no public videos", pl.Title)
	}
	return pl.Title, entries, nil
}

// Resolve returns the watch URL. mpv plays it through yt-dlp itself, which
// picks the best quality; ffplay needs a direct stream, handled by the player.
func (y *YouTube) Resolve(_ context.Context, e Entry) (string, error) {
	vid, ok := strings.CutPrefix(e.ID, "v:")
	if !ok || !ytVideoID.MatchString(vid) {
		return "", fmt.Errorf("%s: %q is not a video id; open playlists first", y.name, e.ID)
	}
	return "https://www.youtube.com/watch?v=" + vid, nil
}

// convert keeps full-length videos and playlists. URLs are rebuilt from
// validated ids, never taken from yt-dlp's output.
func (y *YouTube) convert(in []ytEntry, channel string, minLength float64) []Entry {
	var out []Entry
	for _, e := range in {
		switch {
		case e.IEKey == "YoutubeTab" && ytPlaylistID.MatchString(e.ID):
			out = append(out, Entry{
				Provider: y.name, ID: "pl:" + e.ID, Name: e.Title, Dir: true,
				Info: join("playlist", channel),
			})
		case (e.IEKey == "Youtube" || e.IEKey == "") && ytVideoID.MatchString(e.ID):
			if strings.Contains(e.URL, "/shorts/") {
				continue
			}
			info := ""
			if e.Duration != nil {
				if *e.Duration < minLength {
					continue
				}
				info = humanDuration(*e.Duration)
			}
			out = append(out, Entry{
				Provider: y.name, ID: "v:" + e.ID, Name: e.Title,
				Info: join(info, channel),
				URL:  "https://www.youtube.com/watch?v=" + e.ID,
			})
		}
	}
	return out
}

// fetch runs yt-dlp on a channel search or playlist, within the shared rate
// limit, retrying when YouTube answers 429.
func (y *YouTube) fetch(ctx context.Context, target string, limit int, v any) error {
	args := []string{
		"--ignore-config", "--no-warnings", "--flat-playlist", "-J",
		"--socket-timeout", "15", "--playlist-end", fmt.Sprint(limit), "--", target,
	}
	const retries = 3
	for attempt := 0; ; attempt++ {
		select {
		case ytSlots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		err := ytLimiter.Wait(ctx)
		var stdout, stderr []byte
		if err == nil {
			stdout, stderr, err = y.run(ctx, args...)
		}
		<-ytSlots
		if err == nil {
			if jerr := json.Unmarshal(stdout, v); jerr != nil {
				return fmt.Errorf("yt-dlp output is not JSON: %v", jerr)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("yt-dlp is not installed (brew install yt-dlp)")
		}
		msg := lastLine(stderr)
		if !bytes.Contains(stderr, []byte("HTTP Error 429")) || attempt >= retries {
			if msg == "" {
				msg = err.Error()
			}
			return errors.New(msg)
		}
		d := time.Duration(rand.Int63n(int64(2*time.Second<<attempt))) + time.Second
		if err := y.sleep(ctx, d); err != nil {
			return err
		}
	}
}

func runYtDlp(ctx context.Context, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

func lastLine(b []byte) string {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	s := strings.TrimSpace(lines[len(lines)-1])
	s = strings.TrimPrefix(s, "ERROR: ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func join(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, " · ")
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
