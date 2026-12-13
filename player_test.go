package main

import (
	"context"
	"testing"
)

func TestIsYouTube(t *testing.T) {
	for u, want := range map[string]bool{
		"https://www.youtube.com/watch?v=x": true, "https://youtu.be/x": true,
		"https://m.youtube.com/watch?v=x": true, "https://archive.org/download/x": false,
		"https://notyoutube.com/x": false, "https://youtube.com.evil.org/x": false,
	} {
		if got := isYouTube(u); got != want {
			t.Errorf("isYouTube(%q) = %v", u, got)
		}
	}
}

func TestStreamForPassesThroughWithoutYtDlp(t *testing.T) {
	// mpv plays YouTube pages itself; non-YouTube URLs never touch yt-dlp.
	for _, c := range [][2]string{
		{"mpv", "https://www.youtube.com/watch?v=aaaaaaaaaa1"},
		{"ffplay", "https://archive.org/download/a/b.mp4"},
	} {
		got, err := streamFor(context.Background(), c[0], c[1])
		if err != nil || got != c[1] {
			t.Errorf("streamFor(%s, %s) = %q, %v", c[0], c[1], got, err)
		}
	}
}

func TestPlayerCmdRejectsNonHTTP(t *testing.T) {
	for _, u := range []string{"--script=/tmp/x.lua", "file:///etc/passwd", "ytdl://x", ""} {
		if _, err := playerCmd("mpv", u); err == nil {
			t.Errorf("playerCmd accepted %q", u)
		}
	}
}
