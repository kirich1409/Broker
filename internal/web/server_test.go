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
	call("GET", "/api/v1/leases", "", "", "", "", 401)
	call("GET", "/api/v1/leases/acq_example", "", "", "", "", 401)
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
	call("POST", "/api/v1/leases", origin, "", "", "", 405)
	call("GET", "/api/v1/leases", "https://invalid.example", "", "", "", 403)
	for _, path := range []string{"?before=bad", "?after=1", "?from=3&from=4", "?lease-id=bad", "/acq_example?before=1", "/acq_example/logs"} {
		call("GET", "/api/v1/leases"+path, "", "", "", "", 400)
	}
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

func TestWebProjections(t *testing.T) {
	const task = `{"job-id":"job_public","artifacts":[{"name":"secret-output"}],"log-expires-at":1,
 "argv":["secret-command"],"env":{"key":"secret-env"},"memory-shadow":{"launch":{"decision":"start"}}}`
	const jobs = `{"jobs":[` + task + `]}`
	const lease = `{"acquire-id":"acq_public","task-id":"<public>","record":"secret-record",
 "lease-id":"secret-token","connection":{"address":"secret-address"},"request-id":"secret-request"}`
	for method, raw := range map[string]string{
		"v1.jobs": jobs, "v1.status": task,
		"v1.leases":       `{"leases":[` + lease + `]}`,
		"v1.lease-events": `{"lease":` + lease + `,"events":[{"kind":"state","resources":2,"jobs":1,"id":"secret-resource"}]}`,
		"v1.overview": `{"active":` + jobs + `,"leases":{"requests":[` + lease + `],
 "resources":[{"variants":[["secret-tag"]],"choices":{"key":["secret-choice"]}}]}}`,
	} {
		data := projection(method)
		if err := json.Unmarshal([]byte(raw), data); err != nil {
			t.Fatal(method, err)
		}
		stripPrivate(data)
		body, err := json.Marshal(data)
		if err != nil || strings.Contains(string(body), "secret") || strings.Contains(string(body), "log-expires-at") || !strings.Contains(string(body), "public") {
			t.Fatalf("unsafe or empty %s projection", method)
		}
		if method == "v1.status" && !strings.Contains(string(body), "memory-shadow") {
			t.Fatal("missing forecast")
		}
	}
}
