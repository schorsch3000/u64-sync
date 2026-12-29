// Package web serves the status API and the htmx UI.
package web

import (
	"archive/zip"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/schorsch3000/u64-sync/internal/config"
	"github.com/schorsch3000/u64-sync/internal/copier"
	"github.com/schorsch3000/u64-sync/internal/crawler"
	"github.com/schorsch3000/u64-sync/internal/devconfig"
	"github.com/schorsch3000/u64-sync/internal/device"
	"github.com/schorsch3000/u64-sync/internal/meter"
	"github.com/schorsch3000/u64-sync/internal/mirror"
	"github.com/schorsch3000/u64-sync/internal/snapshot"
	"github.com/schorsch3000/u64-sync/internal/store"
	"github.com/schorsch3000/u64-sync/internal/throttle"
	"github.com/schorsch3000/u64-sync/internal/verify"
)

// Instance identifies this running process. It changes on every restart, so a
// browser that sees a different value knows the server was redeployed.
var Instance = strconv.FormatInt(time.Now().UnixNano(), 36)

//go:embed static templates
var assets embed.FS

type Server struct {
	Store     *store.Store
	Device    *device.Monitor
	Crawler   *crawler.Crawler
	Copier    *copier.Copier
	Snapshots *snapshot.Manager
	Throttle  *throttle.Throttle
	Mirror    *mirror.Mirror
	Verifier  *verify.Verifier
	DevConfig *devconfig.Syncer
	Roots     []string

	// MQTT is shown on the /mqtt page; the page documents the topics even when it is off.
	MQTT config.MQTT

	// Basic auth is enforced when Password is not empty. /healthz is always open.
	User, Password string

	pages map[string]*template.Template
}

type throttleView struct {
	KBps    int  `json:"kbytes_per_second"` // 0 = unlimited
	DelayMS int  `json:"command_delay_ms"`
	Paused  bool `json:"paused"`
	// PausedUntil is an RFC 3339 UTC time, empty when not paused.
	PausedUntil string        `json:"paused_until"`
	PausedAt    string        `json:"-"` // local clock time, for the page
	PausedLeft  time.Duration `json:"-"`
}

type status struct {
	Time       time.Time        `json:"time"`
	Device     device.State     `json:"device"`
	Roots      []string         `json:"roots"`
	Crawler    crawler.Status   `json:"crawler"`
	Copier     copier.Status    `json:"copier"`
	Counts     store.Counts     `json:"counts"`
	Snapshots  snapshot.Status  `json:"snapshots"`
	Verify     verify.Status    `json:"verify"`
	DevConfig  devconfig.Status `json:"device_config"`
	Throttle   throttleView     `json:"throttle"`
	CompleteAt string           `json:"last_complete_sync,omitempty"`
	CrawlOKAt  string           `json:"last_complete_crawl,omitempty"`
	Problems   []store.Problem  `json:"-"`
}

func (s *Server) status() status {
	c, _ := s.Store.Counts()
	pr, _ := s.Store.Problems(15)
	return status{
		Time: time.Now(), Device: s.Device.State(), Roots: s.Roots,
		Crawler: s.Crawler.Status(), Copier: s.Copier.Status(), Counts: c, Snapshots: s.Snapshots.Status(), Verify: s.Verifier.Status(), DevConfig: s.DevConfig.Status(),
		Throttle:   s.throttleView(),
		CompleteAt: s.Store.GetKV("complete_at"), CrawlOKAt: s.Store.GetKV("crawl_ok_at"),
		Problems: pr,
	}
}

func (s *Server) throttleView() throttleView {
	bps, delay := s.Throttle.Settings()
	v := throttleView{KBps: bps / 1024, DelayMS: int(delay / time.Millisecond)}
	if until := s.Throttle.PausedUntil(); !until.IsZero() {
		v.Paused, v.PausedUntil = true, until.UTC().Format(time.RFC3339)
		v.PausedAt, v.PausedLeft = until.Local().Format("15:04 MST"), time.Until(until)
	}
	return v
}

func humanBytes(n int64) string {
	const u = "KMGT"
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n)/1024, 0
	for f >= 1024 && i < len(u)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %ciB", f, u[i])
}

func humanDur(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func agoFn(t time.Time) string {
	if t.IsZero() || t.Year() < 2000 {
		return "never"
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return d.String() + " ago"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

var funcs = template.FuncMap{
	"bytes": humanBytes,
	"ago":   agoFn,
	"speed": func(bps float64) string {
		if bps < 1 {
			return "0 B/s"
		}
		return humanBytes(int64(bps)) + "/s"
	},
	"dur": humanDur,
	"eta": func(pending int64, r meter.Rates) string {
		rate := r.Last1m
		if rate <= 0 {
			rate = r.Sync
		}
		if pending <= 0 || !r.Running || rate <= 0 {
			return ""
		}
		secs := float64(pending) / rate
		if secs > 365*24*3600 {
			return "more than a year"
		}
		return "about " + humanDur(time.Duration(secs*float64(time.Second)))
	},
	"sub": func(a, b int) int { return a - b },
	"pct": func(a, b int) int {
		if b <= 0 {
			return 0
		}
		return a * 100 / b
	},
	"agostr": func(rfc3339 string) string {
		t, err := time.Parse(time.RFC3339, rfc3339)
		if err != nil {
			return rfc3339
		}
		return agoFn(t)
	},
	"date": func(unix int64) string { return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04") },
	"unixtime": func(unix int64) string {
		if unix <= 0 {
			return ""
		}
		return time.Unix(unix, 0).Format("15:04:05")
	},
	"str":      func(v any) string { return fmt.Sprint(v) },
	"instance": func() string { return Instance },
}

func (s *Server) load() error {
	s.pages = map[string]*template.Template{}
	for _, name := range []string{"index", "files", "mqtt"} {
		t, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/base.html", "templates/"+name+".html", "templates/status.html")
		if err != nil {
			return err
		}
		s.pages[name] = t
	}
	return nil
}

func (s *Server) render(w http.ResponseWriter, page, block string, data any) {
	var err error
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if block != "" {
		err = s.pages[page].ExecuteTemplate(w, block, data)
	} else {
		err = s.pages[page].ExecuteTemplate(w, "base", data)
	}
	if err != nil {
		slog.Error("render", "page", page, "err", err)
	}
}

func (s *Server) Handler() (http.Handler, error) {
	if err := s.load(); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	top := http.NewServeMux()
	top.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		// Also the browser's liveness probe: X-Instance proves the answer comes from this
		// app (not a proxy error page) and tells the page whether it is stale.
		w.Header().Set("X-Instance", Instance)
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, "ok\n")
	})
	top.Handle("/", s.auth(mux))
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	// Browsers ask for /favicon.ico regardless of the <link>; answer with the same SVG.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		b, _ := fs.ReadFile(static, "favicon.svg")
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { s.render(w, "index", "", s.status()) })
	mux.HandleFunc("GET /ui/status", func(w http.ResponseWriter, r *http.Request) { s.render(w, "index", "status", s.status()) })

	// Actions return the refreshed status partial so htmx can swap it in place.
	act := func(f func(r *http.Request) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := f(r); err != nil {
				slog.Warn("action", "path", r.URL.Path, "err", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.render(w, "index", "status", s.status())
		}
	}
	mux.HandleFunc("POST /ui/crawl", act(func(r *http.Request) error {
		select {
		case s.Crawler.Trigger <- struct{}{}:
		default:
		}
		return nil
	}))
	mux.HandleFunc("POST /ui/pause", act(func(r *http.Request) error {
		d, err := throttle.ParsePause(r.FormValue("duration"))
		if err != nil {
			return err
		}
		s.Throttle.PauseFor(d)
		return nil
	}))
	mux.HandleFunc("POST /ui/resume", act(func(r *http.Request) error {
		s.Throttle.Resume()
		return nil
	}))
	wakeCopier := func() {
		select {
		case s.Copier.Wake <- struct{}{}:
		default:
		}
	}
	mux.HandleFunc("POST /ui/retry", act(func(r *http.Request) error {
		// root and path both set: one file; neither: all failing files
		root, path := r.FormValue("root"), r.FormValue("path")
		if (root == "") != (path == "") {
			return fmt.Errorf("root and path go together")
		}
		if _, err := s.Store.RetryFailing(root, path); err != nil {
			return err
		}
		wakeCopier()
		return nil
	}))
	mux.HandleFunc("POST /ui/forget-errors", act(func(r *http.Request) error {
		_, err := s.Store.ForgetFailing()
		return err
	}))
	mux.HandleFunc("POST /ui/snapshot", act(func(r *http.Request) error { return s.Snapshots.Now() }))
	mux.HandleFunc("POST /ui/approve", act(func(r *http.Request) error {
		root := r.FormValue("root")
		for _, known := range s.Roots {
			if known == root {
				s.Crawler.ApproveBrake(root)
				return nil
			}
		}
		return fmt.Errorf("unknown root %q", root)
	}))
	mux.HandleFunc("POST /ui/throttle", act(func(r *http.Request) error {
		kb, err1 := strconv.Atoi(r.FormValue("kbps"))
		ms, err2 := strconv.Atoi(r.FormValue("delay_ms"))
		if err1 != nil || err2 != nil || kb < 0 || ms < 0 || ms > 60000 {
			return fmt.Errorf("invalid throttle values")
		}
		s.Throttle.Set(kb*1024, time.Duration(ms)*time.Millisecond)
		s.Store.SetKV("throttle_bps", strconv.Itoa(kb*1024))
		s.Store.SetKV("throttle_delay_ms", strconv.Itoa(ms))
		return nil
	}))

	mux.HandleFunc("GET /files/{path...}", s.files)
	mux.HandleFunc("GET /dl/{path...}", s.download)
	mux.HandleFunc("GET /devconfig", s.devConfig)
	mux.HandleFunc("GET /mqtt", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, "mqtt", "", struct {
			Enabled                   bool
			Broker, Prefix, Republish string
		}{s.MQTT.Enabled, s.MQTT.Broker, s.MQTT.Prefix, s.MQTT.Republish.String()})
	})
	mux.HandleFunc("GET /zip/{path...}", s.zip)

	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(s.status())
	})
	mux.HandleFunc("POST /api/crawl", func(w http.ResponseWriter, r *http.Request) {
		select {
		case s.Crawler.Trigger <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return top, nil
}

// auth enforces HTTP basic auth when a password is configured.
func (s *Server) auth(next http.Handler) http.Handler {
	if s.Password == "" {
		return next
	}
	// Compare fixed-length digests so neither length nor content leaks through timing.
	sum := func(v string) [32]byte { return sha256.Sum256([]byte(v)) }
	wantU, wantP := sum(s.User), sum(s.Password)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		gotU, gotP := sum(u), sum(p)
		okU := subtle.ConstantTimeCompare(gotU[:], wantU[:])
		okP := subtle.ConstantTimeCompare(gotP[:], wantP[:])
		if !ok || okU&okP != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="U64 Sync", charset="UTF-8"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// resolve splits a URL path like "SD/Games/x" into the configured root ("/SD") and the rest.
func (s *Server) resolve(p string) (root, rel string, ok bool) {
	p = strings.Trim(p, "/")
	first, rest, _ := strings.Cut(p, "/")
	for _, r := range s.Roots {
		if strings.TrimPrefix(r, "/") == first {
			return r, rest, true
		}
	}
	return "", "", false
}

type crumb struct{ Name, URL string }

type filesView struct {
	Title    string
	Crumbs   []crumb
	Roots    []rootRow
	Entries  []store.DirEntry
	Base     string // URL prefix of the current dir, for links
	ZipURL   string
	IsRoot   bool
	NoteDead bool
}

type rootRow struct {
	Name    string
	Files   int
	Bytes   int64
	Pending int
}

func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	p := strings.Trim(r.PathValue("path"), "/")
	v := filesView{Title: "Files"}
	if p == "" {
		v.IsRoot = true
		for _, root := range s.Roots {
			n, b, pend, _ := s.Store.DirStat(root, "")
			v.Roots = append(v.Roots, rootRow{strings.TrimPrefix(root, "/"), n, b, pend})
		}
		s.render(w, "files", "", v)
		return
	}
	root, rel, ok := s.resolve(p)
	if !ok || path.Clean(rel) != rel && rel != "" {
		http.NotFound(w, r)
		return
	}
	ents, err := s.Store.ListDir(root, rel)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if len(ents) == 0 && rel != "" {
		http.NotFound(w, r)
		return
	}
	v.Entries, v.Base, v.ZipURL = ents, "/files/"+p+"/", "/zip/"+p
	v.Crumbs = []crumb{{"/", "/files/"}}
	acc := ""
	for _, part := range strings.Split(p, "/") {
		acc += "/" + part
		v.Crumbs = append(v.Crumbs, crumb{part, "/files" + acc})
	}
	s.render(w, "files", "", v)
}

func (s *Server) localPath(urlPath string) (string, bool) {
	root, rel, ok := s.resolve(urlPath)
	if !ok || rel == "" {
		return "", false
	}
	p, err := s.Mirror.Path(root, rel)
	return p, err == nil
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	p, ok := s.localPath(r.PathValue("path"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := mirror.OpenShared(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(p)))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, filepath.Base(p), st.ModTime(), f)
}

// devConfig serves the saved device configuration (.cfg, loadable on the device).
func (s *Server) devConfig(w http.ResponseWriter, r *http.Request) {
	if s.DevConfig == nil || !s.DevConfig.Status().Enabled {
		http.NotFound(w, r)
		return
	}
	f, err := mirror.OpenShared(s.DevConfig.Path())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	name := filepath.Base(s.DevConfig.Path())
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

// zip streams a directory (or a whole root) of the mirror as a zip archive.
func (s *Server) zip(w http.ResponseWriter, r *http.Request) {
	urlPath := strings.Trim(r.PathValue("path"), "/")
	root, rel, ok := s.resolve(urlPath)
	if !ok {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(s.Mirror.Current, strings.TrimPrefix(root, "/"))
	if rel != "" {
		var err error
		if dir, err = s.Mirror.Path(root, rel); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", strings.ReplaceAll(urlPath, "/", "_")+".zip"))
	zw := zip.NewWriter(w)
	defer zw.Close()
	base := filepath.Dir(dir)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rp, _ := filepath.Rel(base, p)
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return nil
		}
		h.Name, h.Method = filepath.ToSlash(rp), zip.Deflate
		out, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		f, err := mirror.OpenShared(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		_, err = io.Copy(out, f)
		return err
	})
}
