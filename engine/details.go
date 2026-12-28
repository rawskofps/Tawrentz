package main

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// ---- the details page

const (
	speedEvery = 2   // seconds between points on the graph
	speedKeep  = 150 // five minutes' worth
)

type trackInfo struct {
	next  time.Time
	found int // people it told us about last time
	busy  bool
	seeds int // how many it says have everything, or -1
}

type fileView struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Progress float64 `json:"progress"`
	Skip     bool    `json:"skip"`
}

type trackerView struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok, error, busy, off
	Error  string `json:"error"`
	Found  int    `json:"found"`
	Next   int    `json:"next"` // seconds
}

type detailView struct {
	Hash       string        `json:"hash"`
	Folder     string        `json:"folder"`
	Added      int64         `json:"added"`
	Finished   int64         `json:"finished"`
	Downloaded int64         `json:"downloaded"`
	Pieces     int           `json:"pieces"`
	PieceSize  int64         `json:"pieceSize"`
	Private    bool          `json:"private"`
	Files      []fileView    `json:"files"`
	FileCount  int           `json:"fileCount"`
	Trackers   []trackerView `json:"trackers"`
	Speed      [][2]float64  `json:"speed"` // down and up, oldest first
}

const maxFilesShown = 1000

func (t *Torrent) details() detailView {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := detailView{Hash: t.hex(), Folder: t.dir, Added: t.added.Unix(), Downloaded: t.downloaded, Private: t.private(),
		Files: []fileView{}, Trackers: []trackerView{}, Speed: append([][2]float64{}, t.speed...)}
	if !t.completed.IsZero() {
		v.Finished = t.completed.Unix()
	}
	now := time.Now()
	for _, tr := range t.trackers {
		_, host, _ := strings.Cut(tr, "://")
		host, _, _ = strings.Cut(host, "/")
		if i := strings.LastIndex(host, "@"); i >= 0 {
			host = host[i+1:]
		}
		x := trackerView{Name: host, Status: "off"}
		if i := t.track[tr]; i != nil && t.cancel != nil {
			x.Found, x.Next = i.found, max(0, int(i.next.Sub(now).Seconds()))
			switch {
			case i.busy:
				x.Status = "busy"
			case t.trErr[tr] != "":
				x.Status, x.Error = "error", cleanError(t.trErr[tr])
			default:
				x.Status = "ok"
			}
		}
		v.Trackers = append(v.Trackers, x)
	}
	if t.info == nil {
		return v
	}
	v.Pieces, v.PieceSize = t.info.N(), t.info.PieceLen
	for i := range t.info.Files {
		f := &t.info.Files[i]
		if f.Pad {
			continue
		}
		if v.FileCount++; v.FileCount <= maxFilesShown {
			v.Files = append(v.Files, fileView{joinName(f, t.info), f.Length, t.fileProgress(f), i < len(t.skip) && t.skip[i]})
		}
	}
	return v
}

func joinName(f *File, in *Info) string {
	if len(f.Path) == 0 {
		return in.Name
	}
	return strings.Join(f.Path, "/")
}

// fileProgress is how much of a file has arrived and been checked.
func (t *Torrent) fileProgress(f *File) float64 {
	if f.Length == 0 {
		if t.complete() {
			return 1
		}
		return 0
	}
	got, pl, end := int64(0), t.info.PieceLen, f.Offset+f.Length
	for p := f.Offset / pl; p*pl < end; p++ {
		if t.have[p] {
			got += min(end, (p+1)*pl) - max(f.Offset, p*pl)
		}
	}
	return float64(got) / float64(f.Length)
}

// cleanError turns network jargon into something readable. It also keeps web
// addresses out, as private trackers put personal keys in them.
func cleanError(s string) string {
	l := strings.ToLower(s)
	for _, x := range [][2]string{{"no such host", "Address not found"}, {"timeout", "No answer"}, {"deadline exceeded", "No answer"}, {"refused", "Connection refused"},
		{"certificate", "Its security certificate isn’t valid"}, {"unreachable", "Can’t be reached"}, {"://", "Can’t connect"}} {
		if strings.Contains(l, x[0]) {
			return x[1]
		}
	}
	return cleanClient(s)
}

func (t *Torrent) sample() { // holds mu, once a second
	if t.tick%speedEvery != 0 {
		return
	}
	t.speed = append(t.speed, [2]float64{t.dRate, t.uRate})
	if len(t.speed) > speedKeep {
		t.speed = append([][2]float64{}, t.speed[len(t.speed)-speedKeep:]...)
	}
}

// ---- the seeding goal

// reachedGoal stops sharing once a torrent has given back as many times its own
// size as the person asked for. Resuming it afterwards shares without a limit.
func (t *Torrent) checkGoal(goal float64) {
	t.mu.Lock()
	hit := goal > 0 && t.cancel != nil && t.complete() && !t.keep && float64(t.uploaded) >= goal*float64(t.selected)
	if hit {
		t.stopLocked()
		t.goalMet = true
	}
	t.mu.Unlock()
	if hit {
		t.e.dirty.Store(true)
	}
}

// ---- notifications

// notify shows a system notification. Each system sets its own.
var notify = func(title, body string) {}

func (e *Engine) finished(name string) {
	e.mu.Lock()
	quiet := e.set.NoNotes
	e.mu.Unlock()
	if !quiet {
		notify("Download finished", name)
	}
}

// ---- release numbers

var versionIn = regexp.MustCompile(`\d{1,4}(?:\.\d{1,4}){1,3}`)

// releaseVersion finds the version in a release's tag or, failing that, its title.
func releaseVersion(tag, title string) (string, error) {
	t := strings.TrimLeft(strings.TrimSpace(tag), "vV")
	if t != "" && strings.Trim(t, "0123456789.") == "" {
		return t, nil
	}
	for _, s := range []string{tag, title} {
		if v := versionIn.FindString(s); v != "" {
			return v, nil
		}
	}
	return "", errors.New("no version number in that release")
}
