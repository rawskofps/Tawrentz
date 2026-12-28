package main

import (
	"sync"
	"time"
)

// The engine plays the sound itself, so it works while the window is closed.
var lastSound struct {
	sync.Mutex
	at time.Time
}

// chime plays the completion sound, once if several torrents finish together.
func (e *Engine) chime() {
	e.mu.Lock()
	mute := e.set.Mute
	e.mu.Unlock()
	lastSound.Lock()
	soon := time.Since(lastSound.at) < 2*time.Second
	if !mute && !soon {
		lastSound.at = time.Now()
	}
	play := playDone
	lastSound.Unlock()
	if !mute && !soon {
		if f := e.chosenSound(); f == "" || play(f) != nil {
			play("")
		}
	}
}
