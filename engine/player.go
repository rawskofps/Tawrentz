package main

import (
	"errors"
	"net/url"
	"path"
	"strings"
)

// Formats web browsers can usually play by themselves.
var browserPlays = map[string]bool{".mp4": true, ".m4v": true, ".webm": true, ".mp3": true, ".m4a": true, ".wav": true, ".ogg": true, ".flac": true}

// openPlayer plays a local stream in VLC if it's installed, or else in the browser.
var openPlayer = func(addr string) error {
	if openVLC(addr) == nil {
		return nil
	}
	u, err := url.Parse(addr)
	if err == nil && browserPlays[strings.ToLower(path.Ext(u.Path))] {
		return openWeb(addr)
	}
	return errors.New("To watch this type of file, install the free VLC player, then try again.")
}
