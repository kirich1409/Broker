package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPanelSessionAndBoundary(t *testing.T) {
	host := "127.0.0.1:42901"
	p := newPanel(t.TempDir(), host)
	var cookie *http.Cookie
	call := func(method, path, origin, login, csrf, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("X-Broker-Login", login)
		r.Header.Set("X-Broker-CSRF", csrf)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	origin := "http://" + host
	call("GET", "/api/v1/overview", "", "", "", "", 401)
	call("POST", "/session", "https://invalid.example", p.login, "", "", 403)
	call("POST", "/session", origin, "wrong", "", "", 403)
	login := call("POST", "/session", origin, p.login, "", "", 200)
	cookie = login.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("weak session cookie")
	}
	call("POST", "/session", origin, p.login, "", "", 403)
	var header struct{ CSRF string }
	if err := json.Unmarshal(login.Body.Bytes(), &header); err != nil || header.CSRF == "" {
		t.Fatal("missing csrf")
	}
	call("GET", "/session", "", "", "", "", 200)
	call("PATCH", "/api/v1/settings", origin, "", "", "{}", 403)
	call("PATCH", "/api/v1/settings", "", "", header.CSRF, "{}", 403)
	call("PATCH", "/api/v1/settings", origin, "", header.CSRF, `{"providers":{"x":{}}}`, 400)
	call("POST", "/api/v1/submit", origin, "", header.CSRF, "{}", 405)
	for _, path := range []string{"logs", "release", "acquire", "artifact", "../broker.toml"} {
		call("GET", "/api/v1/"+path, "", "", "", "", 404)
	}
	r := httptest.NewRequest("GET", "http://rebound.example/api/v1/overview", nil)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("untrusted Host accepted, code %d", w.Code)
	}
}
