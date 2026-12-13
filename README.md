# VADPLAYER 🍿 🎬

Terminal search and streaming for free, public-domain and openly licensed
movies and TV series. One search queries every provider at once and merges the results.

| Provider   | Source                                   | Content                                   |
|------------|------------------------------------------|-------------------------------------------|
| `archive`  | Internet Archive (archive.org)           | Public-domain films, classic TV, serials  |
| `commons`  | Wikimedia Commons                        | Public-domain films, newsreels, cartoons  |
| `peertube` | PeerTube network, via SepiaSearch        | Openly published videos (15 min or longer) |
| `korean`   | Official YouTube: Korean Film Archive, KBS WORLD TV, KBS Drama | Classic films, full drama episodes |
| `japanese` | Official YouTube: Toei Theater Online, GUNDAM CHANNEL, Muse Asia, Ani-One Asia | Live-action series, films, anime |
| `vadapav`  | vadapav.mov (opt-in)                     | Offline: its DNS has no address record    |

`korean` and `japanese` need [yt-dlp](https://github.com/yt-dlp/yt-dlp) and are on by default when
it is installed. Muse Asia and Ani-One Asia are region-locked to Asia. YouTube videos play best in
mpv; ffplay works only when a video has a combined audio+video stream.

## Korean and Japanese search

Search in Korean, Japanese or English. A query that exactly matches a film or series title on
Wikidata also searches its other-language titles: 오발탄 also searches "The Aimless Bullet",
葬送のフリーレン also searches "Frieren". Titles written without spaces are matched by character
pairs, and for Korean or Japanese queries, results that match none of the titles are dropped.

## Usage

```sh
go build -o vadplayer .
./vadplayer                                    # interactive TUI
./vadplayer search "night of the living dead"  # JSON results from all providers
./vadplayer ls archive night_of_the_living_dead_dvd
./vadplayer play archive night_of_the_living_dead_dvd/Night.mp4 mpv
./vadplayer -p archive,peertube search "dick tracy"   # or VADPLAYER_PROVIDERS=...
./vadplayer search 七人の侍
./vadplayer ls korean pl:<playlist-id>               # browse a series playlist
```

You need `mpv` or `ffplay` (from ffmpeg) to play videos.

## Rate limiting

All providers share one HTTP client (`internal/httpx`) that:

- applies a token-bucket limit per host (see `provider.HostLimits`);
- retries 429/502/503/504 responses and transient network errors up to 4 times,
  with capped exponential backoff and full jitter;
- obeys `Retry-After`, and a 429 pauses *all* requests to that host. If
  `Retry-After` is longer than 30 s, it fails fast instead of hanging;
- treats a non-JSON body (an HTML block or challenge page) as an error instead of "no results".

If a provider fails, the other providers' results are still shown, with a warning.
