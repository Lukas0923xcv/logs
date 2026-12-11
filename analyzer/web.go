package main

import (
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

//go:embed templates/*.html static/*
var assets embed.FS

func (a *app) loadTemplates() error {
	funcs := template.FuncMap{
		"usd": func(f float64) string { return fmt.Sprintf("%.2f USD", f) },
		"num": func(n int64) string { return groupDigits(n) },
		"when": func(t time.Time) string {
			if t.IsZero() {
				return "-"
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"dur":   func(d time.Duration) string { return d.Round(time.Second).String() },
		"join":  strings.Join,
		"upper": strings.ToUpper,
		"modelName": func(id string) string {
			if m, ok := modelByID(id); ok {
				return m.Name
			}
			return id
		},
		"viewURL":   a.viewURL,
		"filterURL": a.filterURL,
		"sevClass": func(s string) string {
			switch s {
			case "critical", "high":
				return "bad"
			case "medium":
				return "warn"
			}
			return ""
		},
		"statusClass": func(s string) string {
			switch s {
			case "complete":
				return "ok"
			case "failed", "cancelled", "incomplete":
				return "bad"
			}
			return ""
		},
	}
	a.tpl = map[string]*template.Template{}
	for _, page := range []string{"index", "report", "history", "settings", "error"} {
		t, err := template.New(page).Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return err
		}
		a.tpl[page] = t
	}
	return nil
}

func (a *app) handler() (http.Handler, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.index)
	mux.HandleFunc("GET /report/{day}", a.reportPage)
	mux.HandleFunc("GET /history", a.history)
	mux.HandleFunc("GET /settings", a.settingsPage)
	mux.HandleFunc("POST /settings", a.saveSettings)
	mux.HandleFunc("POST /run", a.run)
	mux.HandleFunc("POST /cancel", a.cancel)
	mux.HandleFunc("GET /healthz", a.healthz)
	static, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	var h http.Handler = mux
	if bp := a.cfg.BasePath; bp != "" {
		strip := http.StripPrefix(bp, mux)
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == bp {
				http.Redirect(w, r, bp+"/", http.StatusMovedPermanently)
				return
			}
			strip.ServeHTTP(w, r)
		})
	}
	// Rejects cross-site POSTs (Sec-Fetch-Site / Origin), so another site
	// cannot start paid runs or change settings through the user's browser.
	cop := http.NewCrossOriginProtection()
	for _, o := range a.cfg.TrustedOrigins {
		if err := cop.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("LOGS_ANALYZE_TRUSTED_ORIGINS: %w", err)
		}
	}
	return a.middleware(cop.Handler(h)), nil
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (a *app) middleware(next http.Handler) http.Handler {
	health := a.cfg.BasePath + "/healthz"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h := sw.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Cache-Control", "no-store")
		if a.auth != nil && r.URL.Path != health && !a.auth.check(r) {
			h.Set("WWW-Authenticate", `Basic realm="logs-analyze", charset="UTF-8"`)
			http.Error(sw, "authentication required", http.StatusUnauthorized)
		} else {
			next.ServeHTTP(sw, r)
		}
		if r.URL.Path != health && !strings.Contains(r.URL.Path, "/static/") {
			log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
		}
	})
}

type page struct {
	Title   string
	Site    string
	Base    string
	Version string
	Nav     string
	Refresh int
	Data    any
}

func (a *app) render(w http.ResponseWriter, status int, name, title, nav string, refresh int, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	p := page{Title: title, Site: a.cfg.Title, Base: a.cfg.BasePath, Version: version, Nav: nav, Refresh: refresh, Data: data}
	if err := a.tpl[name].ExecuteTemplate(w, "page", p); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (a *app) fail(w http.ResponseWriter, status int, msg string) {
	a.render(w, status, "error", http.StatusText(status), "", 0, map[string]any{"Status": status, "Message": msg})
}

func (a *app) redirect(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, a.cfg.BasePath+to, http.StatusSeeOther)
}

func (a *app) index(w http.ResponseWriter, r *http.Request) {
	days, _ := a.arc.rawDays()
	var rep *Report
	if rd := a.st.reportDays(); len(rd) > 0 {
		rep, _ = a.st.report(rd[0])
	}
	cur, running := a.active()
	runs := a.st.runs()
	var lastRun *Run
	if len(runs) > 0 && !running {
		lastRun = &runs[0]
	}
	refresh := 0
	if running {
		refresh = 5
	}
	if len(days) > 30 {
		days = days[:30]
	}
	a.render(w, 200, "index", "Latest review", "index", refresh, map[string]any{
		"Report":    rep,
		"Running":   running,
		"Current":   cur,
		"LastRun":   lastRun,
		"Days":      days,
		"Settings":  a.st.settings(),
		"APIKeySet": a.cfg.APIKeySet,
		"Notice":    r.URL.Query().Get("notice"),
	})
}

func (a *app) reportPage(w http.ResponseWriter, r *http.Request) {
	rep, err := a.st.report(r.PathValue("day"))
	if err != nil {
		a.fail(w, http.StatusNotFound, "There is no report for this day.")
		return
	}
	a.render(w, 200, "report", "Review of "+rep.Day, "history", 0, map[string]any{"Report": rep})
}

func (a *app) history(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Day                string
		Status             string
		Issues, Crit, High int
		Model, Effort      string
		Cost               float64
		Generated          time.Time
	}
	var rows []row
	for _, d := range a.st.reportDays() {
		rep, err := a.st.report(d)
		if err != nil {
			continue
		}
		x := row{Day: d, Status: rep.Status, Issues: len(rep.Issues), Model: rep.Model, Effort: rep.Effort, Cost: rep.Usage.CostUSD, Generated: rep.GeneratedAt}
		for _, is := range rep.Issues {
			switch is.Severity {
			case "critical":
				x.Crit++
			case "high":
				x.High++
			}
		}
		rows = append(rows, x)
	}
	runs := a.st.runs()
	if len(runs) > 50 {
		runs = runs[:50]
	}
	a.render(w, 200, "history", "History", "history", 0, map[string]any{"Reports": rows, "Runs": runs})
}

func (a *app) settingsPage(w http.ResponseWriter, r *http.Request) {
	a.renderSettings(w, 200, a.st.settings(), "", r.URL.Query().Get("saved") != "")
}

func (a *app) renderSettings(w http.ResponseWriter, status int, s Settings, errMsg string, saved bool) {
	tz, _ := time.Now().Zone()
	a.render(w, status, "settings", "Settings", "settings", 0, map[string]any{
		"S": s, "Models": models, "Efforts": efforts, "Error": errMsg, "Saved": saved, "TZ": tz, "APIKeySet": a.cfg.APIKeySet,
		"GitHub": githubView{Enabled: a.cfg.GitHub.enabled(), Repo: a.cfg.GitHub.Repo, MinSeverity: a.cfg.GitHub.MinSeverity, Labels: strings.Join(a.cfg.GitHub.Labels, ", "), Tracked: len(a.st.issueState().Tracked), LastDay: a.st.issueState().LastDay},
	})
}

func (a *app) saveSettings(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		a.fail(w, http.StatusBadRequest, "Could not read the form.")
		return
	}
	s := a.st.settings()
	s.ScheduleEnabled = r.PostForm.Get("schedule_enabled") == "on"
	s.ScheduleTime = strings.TrimSpace(r.PostForm.Get("schedule_time"))
	s.Model = r.PostForm.Get("model")
	s.Effort = r.PostForm.Get("effort")
	s.Redact = r.PostForm.Get("redact") == "on"
	var errs []string
	parseF := func(key string, dst *float64) {
		v, err := strconv.ParseFloat(strings.TrimSpace(r.PostForm.Get(key)), 64)
		if err != nil {
			errs = append(errs, key+" must be a number")
			return
		}
		*dst = v
	}
	parseI := func(key string, dst *int) {
		v, err := strconv.Atoi(strings.TrimSpace(r.PostForm.Get(key)))
		if err != nil {
			errs = append(errs, key+" must be a whole number")
			return
		}
		*dst = v
	}
	parseF("max_cost_usd", &s.MaxCostUSD)
	parseI("max_turns", &s.MaxTurns)
	parseI("digest_kb", &s.DigestKB)
	if len(errs) == 0 {
		if err := a.st.saveSettings(s); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		a.renderSettings(w, http.StatusBadRequest, s, strings.Join(errs, "; "), false)
		return
	}
	log.Printf("settings changed: model %s, effort %s, schedule %v at %s, max %.2f USD", s.Model, s.Effort, s.ScheduleEnabled, s.ScheduleTime, s.MaxCostUSD)
	a.redirect(w, r, "/settings?saved=1")
}

func (a *app) run(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	_ = r.ParseForm()
	if _, err := a.startRun(r.PostForm.Get("day"), "manual"); err != nil {
		a.redirect(w, r, "/?notice="+url.QueryEscape(err.Error()))
		return
	}
	a.redirect(w, r, "/")
}

func (a *app) cancel(w http.ResponseWriter, r *http.Request) {
	a.cancelRun()
	a.redirect(w, r, "/")
}

func (a *app) healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, err := a.arc.rawDays()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "{\"ok\":false,\"error\":%s}\n", quoteJSON("cannot read the data directory"))
		return
	}
	_, running := a.active()
	fmt.Fprintf(w, "{\"ok\":true,\"version\":%s,\"running\":%v,\"api_key\":%v}\n", quoteJSON(version), running, a.cfg.APIKeySet)
}

// viewURL links to the file in logs-webui, if its URL is configured.
func (a *app) viewURL(day, host, source string) string {
	if a.cfg.WebUIURL == "" || !validName(host) || !validName(source) {
		return ""
	}
	return a.cfg.WebUIURL + "/view/" + day + "/" + host + "/" + source
}

// filterURL opens the web UI's text filter on a distinctive piece of the
// evidence line, so the user lands next to it.
func (a *app) filterURL(day, host, source, text string) string {
	base := a.viewURL(day, host, source)
	if base == "" {
		return ""
	}
	msg := strings.TrimSpace(messagePart(text))
	if i := strings.Index(msg, "<redacted"); i >= 0 {
		msg = msg[:i]
	}
	msg = strings.TrimRight(strings.TrimSpace(msg), "…")
	if len(msg) > 60 {
		msg = msg[:60]
	}
	if len(msg) < 8 {
		return base
	}
	return base + "?q=" + url.QueryEscape(msg)
}

func groupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// githubView is what the settings page shows about the GitHub issues; the
// token never leaves the process.
type githubView struct {
	Enabled     bool
	Repo        string
	MinSeverity string
	Labels      string
	Tracked     int
	LastDay     string
}
