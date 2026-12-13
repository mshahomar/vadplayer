package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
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

// streamFor adapts a resolved media URL to the player. mpv opens YouTube
// pages itself through yt-dlp, at the best quality. ffplay cannot, so it gets
// yt-dlp's single combined audio+video stream, which many videos lack.
func streamFor(ctx context.Context, player, mediaURL string) (string, error) {
	if player != "ffplay" || !isYouTube(mediaURL) {
		return mediaURL, nil
	}
	out, err := exec.CommandContext(ctx, "yt-dlp", "--ignore-config", "--no-warnings",
		"-f", "b", "-g", "--", mediaURL).Output()
	if errors.Is(err, exec.ErrNotFound) {
		return "", fmt.Errorf("yt-dlp is not installed (brew install yt-dlp)")
	}
	if err != nil {
		return "", fmt.Errorf("this video has no combined audio+video stream that ffplay can open; play it with mpv instead")
	}
	direct, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return direct, nil // playerCmd validates it
}

func isYouTube(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "youtube.com" || h == "youtu.be" || strings.HasSuffix(h, ".youtube.com")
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
