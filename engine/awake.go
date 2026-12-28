package main

import "time"

// working reports whether any torrent is downloading or being shared.
func (e *Engine) working() bool {
	if e.cast.now() != nil {
		return true
	}
	for _, t := range e.list() {
		t.mu.Lock()
		on := t.cancel != nil
		t.mu.Unlock()
		if on {
			return true
		}
	}
	return false
}

// stayAwake stops the computer from dozing off while there's work to do and it
// is plugged in. Closing a laptop's lid or choosing Sleep still works.
func (e *Engine) stayAwake() {
	on := false
	for {
		e.mu.Lock()
		allowed := !e.set.Sleep
		e.mu.Unlock()
		if want := allowed && e.working(); want || on {
			keepAwake(want)
			on = want
		}
		time.Sleep(10 * time.Second)
	}
}
