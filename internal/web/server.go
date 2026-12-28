// Package web is an optional loopback adapter. It has no database handle,
// execution endpoint or arbitrary RPC passthrough.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"resourcebroker/internal/api"
	"resourcebroker/internal/config"
	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/job"
	"resourcebroker/internal/store"
)

//go:embed static/*
var files embed.FS

type panel struct {
	dir, host, login, session, csrf, cookie string
	claimed                                 atomic.Bool
	seen                                    atomic.Int64
	streams                                 chan struct{}
	calls                                   chan struct{}
}

func newPanel(dir, host string) *panel {
	p := &panel{dir: dir, host: host, login: job.ID("access"), session: job.ID("session"), csrf: job.ID("csrf"), cookie: "rb_" + strings.ReplaceAll(host, ":", "_"), streams: make(chan struct{}, 4), calls: make(chan struct{}, 6)}
	p.touch()
	return p
}

func (p *panel) touch() { p.seen.Store(time.Now().UnixMilli()) }

func Run(parent context.Context, dir string, idle time.Duration, out io.Writer) error {
	if idle < time.Second {
		return errors.New("idle-timeout must be at least 1s")
	}
	cli, err := api.Connect(dir)
	if err != nil {
		return err
	}
	cli.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	p := newPanel(dir, listener.Addr().String())
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192, BaseContext: func(net.Listener) context.Context { return ctx }}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		tick := time.NewTicker(min(idle/2, 15*time.Second))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				// Let SSE handlers flush the final event and HTTP chunk before
				// tearing down connections. Bound the exit even for a slow peer.
				grace, stop := context.WithTimeout(context.Background(), 2*time.Second)
				if err := srv.Shutdown(grace); err != nil {
					srv.Close()
				}
				stop()
				return
			case <-tick.C:
				if time.Since(time.UnixMilli(p.seen.Load())) >= idle && len(p.streams) == 0 {
					cancel()
				}
			}
		}
	}()
	if _, err = fmt.Fprintf(out, "http://%s/#access=%s\n", p.host, p.login); err != nil {
		return err
	}
	err = srv.Serve(listener)
	cancel()
	<-drained
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func deny(w http.ResponseWriter, status int, reason string) {
	write(w, status, map[string]string{"reason": reason})
}

func (p *panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	origin := r.Header.Get("Origin")
	if r.Host != p.host || (origin != "" && origin != "http://"+p.host) || (r.Method != "GET" && origin == "") {
		deny(w, 403, "origin")
		return
	}
	path := r.URL.Path
	if r.Method == "GET" {
		switch path {
		case "/", "/app.js", "/style.css", "/mark.svg":
			if path == "/" {
				path = "/index.html"
			}
			b, err := files.ReadFile("static" + path)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			h.Set("Content-Type", map[string]string{"/index.html": "text/html; charset=utf-8", "/app.js": "text/javascript; charset=utf-8", "/style.css": "text/css; charset=utf-8", "/mark.svg": "image/svg+xml"}[path])
			w.Write(b)
			return
		}
	}
	if path == "/session" && r.Method == "POST" {
		if !equal(r.Header.Get("X-Broker-Login"), p.login) || !p.claimed.CompareAndSwap(false, true) {
			deny(w, 403, "login_expired")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: p.cookie, Value: p.session, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		p.touch()
		write(w, 200, map[string]string{"csrf": p.csrf})
		return
	}
	ck, err := r.Cookie(p.cookie)
	if err != nil || !p.claimed.Load() || !equal(ck.Value, p.session) {
		deny(w, 401, "session_required")
		return
	}
	p.touch()
	if path == "/session" && r.Method == "GET" {
		write(w, 200, map[string]string{"csrf": p.csrf})
		return
	}
	if r.Method == "GET" && path == "/api/v1/events" {
		p.events(w, r)
		return
	}
	select {
	case p.calls <- struct{}{}:
		defer func() { <-p.calls }()
	default:
		deny(w, 429, "busy")
		return
	}
	var method string
	var params any = struct{}{}
	if r.Method == "PATCH" && path == "/api/v1/settings" {
		if !equal(r.Header.Get("X-Broker-CSRF"), p.csrf) || r.Header.Get("Content-Type") != "application/json" {
			deny(w, 403, "csrf")
			return
		}
		var patch config.Patch
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&patch) != nil || dec.Decode(new(any)) != io.EOF {
			deny(w, 400, "invalid_params")
			return
		}
		method = "v1.apply"
		params = patch
	} else if r.Method == "GET" {
		switch {
		case path == "/api/v1/overview":
			method = "v1.overview"
		case path == "/api/v1/settings":
			method = "v1.settings"
		case path == "/api/v1/leases", strings.HasPrefix(path, "/api/v1/leases/"):
			method, params = leaseQuery(r)
			if method == "" {
				deny(w, 400, "invalid_params")
				return
			}
		case path == "/api/v1/jobs" || path == "/api/v1/metrics":
			filter, ok := query(r)
			if !ok {
				deny(w, 400, "invalid_params")
				return
			}
			method = "v1." + strings.TrimPrefix(path, "/api/v1/")
			params = filter
		case strings.HasPrefix(path, "/api/v1/jobs/job_"):
			method = "v1.status"
			params = api.StatusParams{ID: strings.TrimPrefix(path, "/api/v1/jobs/")}
		default:
			http.NotFound(w, r)
			return
		}
	} else {
		deny(w, 405, "method_not_allowed")
		return
	}
	data := projection(method)
	if err = p.call(r.Context(), method, params, data); err != nil {
		var rpc *api.RPCError
		if errors.As(err, &rpc) {
			code := 400
			switch rpc.Data.Reason {
			case "config_conflict":
				code = 409
			case "job_not_found":
				code = 404
			case "busy", "storage_unavailable", "recovering":
				code = 503
			}
			write(w, code, map[string]string{"reason": rpc.Data.Reason, "message": rpc.Message})
			return
		}
		deny(w, 503, "broker_unavailable")
		return
	}
	stripPrivate(data)
	write(w, 200, data)
}

// No untyped RPC passthrough to the browser. The Unix API can grow extra
// fields without automatically exposing them to a dashboard session.
func projection(method string) any {
	switch method {
	case "v1.overview":
		return new(coordinator.Overview)
	case "v1.settings", "v1.apply":
		return new(coordinator.Settings)
	case "v1.status":
		return new(job.Job)
	case "v1.jobs":
		return new(store.Page)
	case "v1.metrics":
		return new(store.Metrics)
	case "v1.leases":
		return new(store.LeasePage)
	case "v1.lease-events":
		return new(store.LeaseTimeline)
	}
	return nil
}

func stripPrivate(data any) {
	switch item := data.(type) {
	case *job.Job:
		item.Artifacts, item.LogExpiresAt = nil, nil
	case *store.Page:
		for i := range item.Jobs {
			stripPrivate(&item.Jobs[i])
		}
	case *coordinator.Overview:
		stripPrivate(&item.Active)
		item.Instances = nil
		for i := range item.Leases.Resources {
			r := &item.Leases.Resources[i]
			r.Variants, r.Choices = nil, nil
		}
	}
}

func leaseQuery(r *http.Request) (string, any) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", nil
	}
	var f store.LeaseFilter
	var timeline store.TimelineFilter
	detail := r.URL.Path != "/api/v1/leases"
	keys := map[string]*int64{"from": &f.From, "to": &f.To, "before": &f.Before}
	if detail {
		timeline.Acquire = strings.TrimPrefix(r.URL.Path, "/api/v1/leases/")
		if timeline.Acquire == "" || strings.Contains(timeline.Acquire, "/") {
			return "", nil
		}
		keys = map[string]*int64{"after": &timeline.After}
	}
	for k, values := range q {
		if len(values) != 1 {
			return "", nil
		}
		v := values[0]
		switch {
		case !detail && k == "acquire-id":
			f.Acquire = v
		case !detail && k == "undated" && (v == "true" || v == "false"):
			f.Undated = v == "true"
		case k == "limit":
			f.Limit, err = strconv.Atoi(v)
			timeline.Limit = f.Limit
		case keys[k] != nil:
			*keys[k], err = strconv.ParseInt(v, 10, 64)
		default:
			return "", nil
		}
		if err != nil {
			return "", nil
		}
	}
	if detail {
		return "v1.lease-events", timeline
	}
	return "v1.leases", f
}

func query(r *http.Request) (store.Filter, bool) {
	q := r.URL.Query()
	f := store.Filter{Workload: q.Get("workload"), Pool: q.Get("pool"), Task: q.Get("task-id"), State: q.Get("state")}
	for k, target := range map[string]*int64{"from": &f.From, "to": &f.To, "before": &f.Before} {
		if v := q.Get(k); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return f, false
			}
			*target = n
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return f, false
		}
		f.Limit = n
	}
	return f, true
}

func (p *panel) call(ctx context.Context, method string, params, out any) error {
	c, err := api.Connect(p.dir)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	return c.Call(method, params, out)
}

func (p *panel) events(w http.ResponseWriter, r *http.Request) {
	select {
	case p.streams <- struct{}{}:
		defer func() { <-p.streams }()
	default:
		deny(w, 429, "busy")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	ctl := http.NewResponseController(w)
	defer func() {
		if r.Context().Err() != nil {
			ctl.SetWriteDeadline(time.Now().Add(time.Second))
			fmt.Fprint(w, "event: shutdown\ndata: 1\n\n")
			ctl.Flush()
		}
	}()
	var after int64
	for {
		var revision int64
		if err := p.call(r.Context(), "v1.watch", api.WatchParams{After: after}, &revision); err != nil {
			return
		}
		ctl.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if after != revision {
			fmt.Fprintf(w, "event: change\ndata: %d\n\n", revision)
			after = revision
		} else {
			fmt.Fprint(w, ": heartbeat\n\n")
		}
		if err := ctl.Flush(); err != nil {
			return
		}
		p.touch()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}
