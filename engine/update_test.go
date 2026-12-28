package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpdate(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.8", "1.7", true}, {"1.10", "1.9", true}, {"1.7.1", "1.7", true}, {"2", "1.9.9", true}, {"1.7", "1.7", false}, {"1.7.0", "1.7", false}, {"1.6.9", "1.7", false}, {"", "1.7", false}, {"beta", "1.7", false}, {"1.8<b>", "1.7", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%q, %q)", c.a, c.b)
		}
	}
	body := `{"tag_name":"v9.1","assets":[{"name":"Tawrentz.dmg","browser_download_url":"https://evil.example/Tawrentz.dmg"},{"name":"other.exe","browser_download_url":"https://github.com/Me/app/releases/download/v9.1/other.exe"},{"name":"Tawrentz-9.1.exe","browser_download_url":"https://github.com/Me/app/releases/download/v9.1/Tawrentz-9.1.exe"}]}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me/app/releases/latest" || body == "" {
			http.Error(w, "{}", 404)
			return
		}
		w.Write([]byte(body))
	}))
	defer s.Close()
	oa, or, oo, ow := updateAPI, updateRepo, osName, openWeb
	defer func() { updateAPI, updateRepo, osName, openWeb = oa, or, oo, ow }()
	opened := ""
	openWeb = func(u string) error { opened = u; return nil }
	e := &Engine{}
	updateRepo = ""
	if _, err := e.checkUpdate(); err == nil || e.getUpdate() == nil {
		t.Fatal("worked with nowhere to look")
	}
	updateAPI, updateRepo = s.URL+"/", "me/app"
	for os, want := range map[string]string{"windows": "https://github.com/Me/app/releases/download/v9.1/Tawrentz-9.1.exe", "mac": "https://github.com/me/app/releases/latest"} {
		osName = os
		if v, err := e.checkUpdate(); v != "9.1" || err != nil {
			t.Fatal(v, err)
		}
		if e.getUpdate(); opened != want {
			t.Fatalf("%s opened %s", os, opened)
		}
	}
	body = `{"tag_name":"v1.0"}`
	if v, err := e.checkUpdate(); v != "" || err != nil || e.update.version != "" {
		t.Fatal("an old release isn't an update", v, err)
	}
	body = ""
	if _, err := e.checkUpdate(); err == nil {
		t.Fatal("no release should be an error")
	}
}
