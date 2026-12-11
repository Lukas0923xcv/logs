package main

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log"
	"strings"
	"sync"
	"time"
)

type app struct {
	cfg    config
	arc    *archive
	st     *store
	claude *claudeClient
	auth   *basicAuth
	tpl    map[string]*template.Template

	mu      sync.Mutex
	current *activeRun
}

type activeRun struct {
	Run
	Progress Progress
	cancel   context.CancelFunc
}

func newApp(cfg config, cc *claudeClient) (*app, error) {
	arc, err := openArchive(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	a := &app{cfg: cfg, arc: arc, st: st, claude: cc}
	if cfg.AuthFile != "" {
		if a.auth, err = loadBasicAuth(cfg.AuthFile); err != nil {
			return nil, err
		}
	}
	if err := a.loadTemplates(); err != nil {
		return nil, err
	}
	// A run that was going when the service stopped is not going any more.
	for _, r := range st.runs() {
		if r.Status == "running" {
			r.Status, r.Message, r.Finished = "failed", "interrupted: the service stopped during the run", time.Now()
			_ = st.putRun(r)
		}
	}
	return a, nil
}

var errBusy = errors.New("a review is already running")

// startRun starts a review in the background. day may be "" or "latest".
func (a *app) startRun(day, trigger string) (Run, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil {
		return Run{}, errBusy
	}
	if !a.cfg.APIKeySet {
		return Run{}, errors.New("no API key: put ANTHROPIC_API_KEY into /etc/logs/analyze.secrets.env and restart logs-analyze")
	}
	if day == "" || day == "latest" {
		days, err := a.arc.rawDays()
		if err != nil || len(days) == 0 {
			return Run{}, errors.New("no collected day found in the archive")
		}
		day = days[0]
	}
	if !validDay(day) {
		return Run{}, fmt.Errorf("not a day: %q", day)
	}
	s := a.st.settings()
	ctx, cancel := context.WithCancel(context.Background())
	r := &activeRun{
		Run:    Run{ID: time.Now().UnixNano(), Day: day, Trigger: trigger, Model: s.Model, Effort: s.Effort, Started: time.Now(), Status: "running"},
		cancel: cancel,
	}
	a.current = r
	_ = a.st.putRun(r.Run)
	go a.execute(ctx, r, s)
	return r.Run, nil
}

func (a *app) execute(ctx context.Context, r *activeRun, s Settings) {
	defer r.cancel()
	log.Printf("review of %s started (%s, %s, effort %s)", r.Day, r.Trigger, s.Model, s.Effort)
	rep, usage, err := a.review(ctx, reviewInput{day: r.Day, trigger: r.Trigger, settings: s, previous: a.st.previousReport(r.Day)},
		func(p Progress) {
			a.mu.Lock()
			r.Progress = p
			a.mu.Unlock()
		})
	run := r.Run
	run.Finished = time.Now()
	run.CostUSD = usage.CostUSD
	switch {
	case errors.Is(err, context.Canceled):
		run.Status, run.Message = "cancelled", "stopped from the web UI"
	case err != nil:
		run.Status, run.Message = "failed", err.Error()
	default:
		if serr := a.st.saveReport(rep); serr != nil {
			run.Status, run.Message = "failed", "saving the report: "+serr.Error()
		} else {
			run.Status, run.Issues = rep.Status, len(rep.Issues)
			run.Message = fmt.Sprintf("%d open issue(s)", len(rep.Issues))
			// Not tied to the run's context: stopping a run after its
			// report is saved must not leave the issues half synced.
			ghCtx, ghCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			note, gerr := a.syncIssues(ghCtx, rep)
			ghCancel()
			if gerr != nil {
				note += "; error: " + gerr.Error()
				log.Printf("GitHub issues for %s: %v", rep.Day, gerr)
			}
			if note != "" {
				run.Message += "; " + note
			}
		}
	}
	log.Printf("review of %s: %s, %s, %.2f USD", run.Day, run.Status, run.Message, run.CostUSD)
	_ = a.st.putRun(run)
	a.mu.Lock()
	a.current = nil
	a.mu.Unlock()
}

func (a *app) cancelRun() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == nil {
		return false
	}
	a.current.cancel()
	return true
}

func (a *app) active() (activeRun, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == nil {
		return activeRun{}, false
	}
	return *a.current, true
}

// scheduler starts the evening review once per day, at the configured time
// or as soon as possible after it (for example after a restart).
func (a *app) scheduler(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		a.scheduleTick(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *app) scheduleTick(now time.Time) {
	s := a.st.settings()
	if !s.ScheduleEnabled {
		return
	}
	today := now.Format("2006-01-02")
	due, _ := time.ParseInLocation("2006-01-02 15:04", today+" "+s.ScheduleTime, now.Location())
	if now.Before(due) || a.st.schedState().LastScheduled == today {
		return
	}
	if _, busy := a.active(); busy {
		return // try again on the next tick
	}
	mark := func(status, msg string) {
		_ = a.st.saveSchedState(schedState{LastScheduled: today})
		if status != "" {
			_ = a.st.putRun(Run{ID: now.UnixNano(), Trigger: "scheduled", Started: now, Finished: now, Status: status, Message: msg})
			log.Printf("scheduled review: %s", msg)
		}
	}
	days, err := a.arc.rawDays()
	if err != nil || len(days) == 0 {
		mark("skipped", "no collected day in the archive")
		return
	}
	day := days[0]
	if r, err := a.st.report(day); err == nil && r.Status == "complete" {
		mark("skipped", fmt.Sprintf("%s was already reviewed; no newer day collected", day))
		return
	}
	if _, err := a.startRun(day, "scheduled"); err != nil {
		mark("failed", err.Error())
		return
	}
	mark("", "")
}

// runOnce is the command-line mode: review one day in the foreground.
func (a *app) runOnce(ctx context.Context, day string) int {
	if _, err := a.startRun(day, "manual"); err != nil {
		log.Print(err)
		return 1
	}
	go func() {
		<-ctx.Done()
		a.cancelRun()
	}()
	last := ""
	for {
		r, ok := a.active()
		if !ok {
			break
		}
		if r.Progress.Last != last {
			last = r.Progress.Last
			log.Printf("  [%d requests, %.2f USD] %s", r.Progress.Requests, r.Progress.CostUSD, last)
		}
		time.Sleep(time.Second)
	}
	runs := a.st.runs()
	if len(runs) == 0 {
		return 1
	}
	r := runs[0]
	if r.Status != "complete" && r.Status != "incomplete" {
		return 1
	}
	rep, err := a.st.report(r.Day)
	if err != nil {
		return 1
	}
	fmt.Printf("%s: %s\n\n", rep.Day, rep.Summary)
	for _, is := range rep.Issues {
		fmt.Printf("[%s] %s (%s)\n  %s\n", strings.ToUpper(is.Severity), is.Title, strings.Join(is.Hosts, ", "), is.Explanation)
	}
	return 0
}
