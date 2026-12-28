package main

import (
	_ "embed"
	"net/http"
)

// The completion sounds and the world map, made by tools/extra.py.
//
//go:embed ui/extra.js
var extraJS []byte

func serveExtra(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(extraJS)
}
