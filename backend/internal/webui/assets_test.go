package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/trick77/ship/kit/spa"

	"github.com/trick77/relume-tv/web"
)

// TestIndexServesAppShell fails rather than skips without a built UI: a gate that ran
// without the UI copied into web/dist must not go green.
func TestIndexServesAppShell(t *testing.T) {
	if !spa.Built(web.FS()) {
		t.Fatal("web/dist holds no UI: run `make ui` (or `make test`) from the repo root")
	}
	srv := NewServer(":0", NewHub(1), fakeSource{}, discardLog())
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, marker := range []string{"app.js", "app.css", `id="app"`} {
		if !strings.Contains(body, marker) {
			t.Fatalf("index.html missing %q", marker)
		}
	}
}

func TestBuiltUIRouting(t *testing.T) {
	srv := NewServer(":0", NewHub(1), fakeSource{}, discardLog())
	srv.assets = fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>shell")},
		"app.js":     {Data: []byte("app()")},
		"font.woff2": {Data: []byte("wOF2font")},
	}
	h := srv.Handler()
	for _, tt := range []struct {
		path, body, cache, ctype string
		code                     int
	}{
		// The shell is revalidated on every load, so an upgrade reaches an open browser.
		{"/", "shell", "no-cache", "text/html", 200},
		// app.js is not content-hashed: no long-lived cache, an upgrade must replace it.
		{"/app.js", "app()", "", "text/javascript", 200},
		// Go's MIME table may lack .woff2 (scratch image): the type then comes from sniffing.
		{"/font.woff2", "wOF2", "", "font/woff2", 200},
		// No client router, relative asset URLs: a nested path's shell would load
		// /setup/app.js as more HTML, so only / gets the shell.
		{"/setup", "", "", "", 404},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
		if rec.Code != tt.code {
			t.Errorf("%s: code = %d, want %d", tt.path, rec.Code, tt.code)
			continue
		}
		if tt.code != 200 {
			continue
		}
		if !strings.Contains(rec.Body.String(), tt.body) {
			t.Errorf("%s: body = %q", tt.path, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != tt.cache {
			t.Errorf("%s: Cache-Control = %q, want %q", tt.path, cc, tt.cache)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, tt.ctype) {
			t.Errorf("%s: Content-Type = %q, want %q", tt.path, ct, tt.ctype)
		}
	}
}
