package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// updateRepo is the GitHub "name/project" whose Releases page holds the downloads.
// While it is empty the app never looks for updates. The app only tells people
// about a new version and opens that page; it never installs anything itself.
var (
	updateRepo = "rawskofps/Tawrentz"
	updateAPI  = "https://api.github.com/repos/"
)

// newer reports whether version a comes after b, as in 1.10 after 1.9.
func newer(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(x), len(y)); i++ {
		var m, n int
		var err error
		if i < len(x) {
			if m, err = strconv.Atoi(x[i]); err != nil || m < 0 || len(x[i]) > 6 {
				return false
			}
		}
		if i < len(y) {
			n, _ = strconv.Atoi(y[i])
		}
		if m != n {
			return m > n
		}
	}
	return false
}

type release struct{ version, file string }

// updateFile reports whether a download is the one for this system. Its name has
// the version in it, as in Tawrentz-2.3.dmg.
func updateFile(name string) bool {
	end := ".dmg"
	if osName == "windows" {
		end = ".exe"
	}
	name = strings.ToLower(name)
	return strings.HasPrefix(name, "tawrentz") && strings.HasSuffix(name, end)
}

func latestRelease(ctx context.Context) (r release, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", updateAPI+updateRepo+"/releases/latest", nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var v struct {
		Tag    string `json:"tag_name"`
		Name   string `json:"name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&v) != nil {
		return r, errors.New("no release information")
	}
	if r.version, err = releaseVersion(v.Tag, v.Name); err != nil {
		return
	}
	for _, a := range v.Assets { // only ever a file from our own releases
		if updateFile(a.Name) && strings.HasPrefix(strings.ToLower(a.URL), strings.ToLower("https://github.com/"+updateRepo+"/releases/download/")) {
			r.file = a.URL
		}
	}
	return r, nil
}

// checkUpdate looks for a newer version now, and returns its number or "".
func (e *Engine) checkUpdate() (string, error) {
	if updateRepo == "" {
		return "", errors.New("Update checks aren’t set up in this version.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := latestRelease(ctx)
	if err != nil {
		return "", errors.New("Couldn’t check for updates. Please try again later.")
	}
	if !newer(r.version, appVersion) {
		r = release{}
	}
	e.mu.Lock()
	e.update = r
	e.mu.Unlock()
	return r.version, nil
}

func (e *Engine) watchUpdates(first, gap time.Duration) {
	if updateRepo == "" {
		return
	}
	time.Sleep(first)
	for {
		e.checkUpdate()
		time.Sleep(gap)
	}
}

// getUpdate has the web browser download the new version's installer, or opens
// the release page if there isn't one for this system.
func (e *Engine) getUpdate() error {
	e.mu.Lock()
	u := e.update.file
	e.mu.Unlock()
	if u == "" {
		u = "https://github.com/" + updateRepo + "/releases/latest"
	}
	if updateRepo == "" || openWeb(u) != nil {
		return errors.New("The download couldn’t be opened.")
	}
	return nil
}
