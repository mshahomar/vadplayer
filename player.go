package main

import (
	"fmt"
	"net/url"
	"os/exec"
)

var players = []string{"mpv", "ffplay"}

// playerCmd builds the player command for a media URL. The URL must be plain
// http(s); mpv also gets "--" so nothing in it can be read as an option.
func playerCmd(player, mediaURL string) (*exec.Cmd, error) {
	u, err := url.Parse(mediaURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("refusing to play %q: not an http(s) URL", mediaURL)
	}
	if _, err := exec.LookPath(player); err != nil {
		return nil, fmt.Errorf("%s is not installed (try: brew install %s)", player, map[string]string{"mpv": "mpv", "ffplay": "ffmpeg"}[player])
	}
	switch player {
	case "mpv":
		return exec.Command("mpv", "--no-terminal", "--", mediaURL), nil
	case "ffplay":
		return exec.Command("ffplay", "-autoexit", "-loglevel", "warning", mediaURL), nil
	}
	return nil, fmt.Errorf("unknown player %q (have: mpv, ffplay)", player)
}

// firstInstalled returns want if installed, else the first installed player.
func firstInstalled(want string) string {
	if _, err := exec.LookPath(want); err == nil {
		return want
	}
	for _, p := range players {
		if _, err := exec.LookPath(p); err == nil {
			return p
		}
	}
	return want
}
