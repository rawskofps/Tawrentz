package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Cat is a category, which can have a folder of its own for new downloads.
type Cat struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

func (e *Engine) catDir(name string) (string, bool) { // e.mu is held
	for _, c := range e.set.Cats {
		if c.Name == name {
			if st, err := os.Stat(c.Dir); c.Dir != "" && err == nil && st.IsDir() {
				return c.Dir, true
			}
			return e.set.Dir, true
		}
	}
	return e.set.Dir, false
}

// editCat adds, changes or removes a category. was is its name so far.
func (e *Engine) editCat(was string, c *Cat) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	at := -1
	for i, x := range e.set.Cats {
		if x.Name == was && was != "" {
			at = i
		}
	}
	if was != "" && at < 0 {
		return errors.New("That category is no longer there.")
	}
	cats := append([]Cat(nil), e.set.Cats...)
	to := ""
	if c != nil {
		c.Name = cleanClient(c.Name)
		if c.Name == "" {
			return errors.New("Give the category a name.")
		}
		if c.Dir != "" {
			if st, err := os.Stat(c.Dir); err != nil || !st.IsDir() || !filepath.IsAbs(c.Dir) {
				return errors.New("That folder can’t be found.")
			}
		}
		for i, x := range cats {
			if i != at && strings.EqualFold(x.Name, c.Name) {
				return errors.New("You already have a category with that name.")
			}
		}
		if to = c.Name; at >= 0 {
			cats[at] = *c
		} else if len(cats) >= 30 {
			return errors.New("That’s the most categories you can have.")
		} else {
			cats = append(cats, *c)
		}
	} else if at >= 0 {
		cats = append(cats[:at], cats[at+1:]...)
	}
	e.set.Cats = cats
	if was != "" && was != to {
		for _, t := range e.torrents {
			t.mu.Lock()
			if t.cat == was {
				t.cat = to
			}
			t.mu.Unlock()
		}
	}
	return nil
}
