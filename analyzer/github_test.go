package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub records the issue API calls of the sync.
type fakeGitHub struct {
	mu       sync.Mutex
	next     int
	created  []map[string]any
	comments map[string][]string
	closed   map[string]bool
	failPost bool
	auth     []string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	path := strings.TrimPrefix(r.URL.Path, "/repos/owner/homelab")
	switch {
	case r.Method == "POST" && path == "/issues":
		if f.failPost {
			w.WriteHeader(403)
			w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
			return
		}
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		f.created = append(f.created, in)
		f.next++
		json.NewEncoder(w).Encode(map[string]any{"number": f.next, "html_url": "https://github.example/issues/" + itoa(f.next), "state": "open"})
	case r.Method == "GET" && strings.HasPrefix(path, "/issues/"):
		n := strings.TrimPrefix(path, "/issues/")
		state := "open"
		if f.closed[n] {
			state = "closed"
		}
		json.NewEncoder(w).Encode(map[string]any{"number": 1, "state": state})
	case r.Method == "POST" && strings.HasSuffix(path, "/comments"):
		n := strings.TrimSuffix(strings.TrimPrefix(path, "/issues/"), "/comments")
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		f.comments[n] = append(f.comments[n], in["body"])
		w.WriteHeader(201)
		w.Write([]byte(`{}`))
	default:
		w.WriteHeader(404)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func newGitHubTestApp(t *testing.T) (*app, *fakeGitHub) {
	t.Helper()
	a, _ := newTestApp(t, &fakeClaude{})
	gh := &fakeGitHub{comments: map[string][]string{}, closed: map[string]bool{}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	a.cfg.GitHub = githubConfig{
		Repo: "owner/homelab", Token: "test-token", API: srv.URL, MinSeverity: "high",
		Labels:         []string{"log-review", "maintenance"},
		SeverityLabels: map[string]string{"critical": "P1 Critical", "high": "P2 High"},
		HostLabels:     map[string]string{"web01": "web"},
	}
	return a, gh
}

func report(day string, issues ...Issue) *Report {
	return &Report{Day: day, Status: "complete", Trigger: "scheduled", Model: "claude-opus-5-5", Effort: "high", Issues: issues}
}

func backupIssue(title, prev string) Issue {
	return Issue{Title: title, PreviousTitle: prev, Severity: "high", Status: "unresolved", Hosts: []string{"web01"},
		Occurrences: 20, FirstSeen: "01:00", LastSeen: "01:19", Explanation: "No later success.", Suggestion: "Free space on the target.",
		Evidence: []Evidence{{Host: "web01", Source: "journald.log", Line: 20, Text: "backup.sh[1019]: ERROR upload failed: disk full"}}}
}

func TestGitHubIssueLifecycle(t *testing.T) {
	a, gh := newGitHubTestApp(t)
	ctx := context.Background()
	low := Issue{Title: "nginx slow", Severity: "low", Status: "unclear", Hosts: []string{"web01"}}

	// Day 1: the high problem opens an issue, the low one does not.
	note, err := a.syncIssues(ctx, report("2026-12-10", backupIssue("backup.sh on web01 fails: disk full", ""), low))
	if err != nil || !strings.Contains(note, "1 opened") {
		t.Fatalf("day 1: %q, %v", note, err)
	}
	if len(gh.created) != 1 {
		t.Fatalf("created %d issues", len(gh.created))
	}
	c := gh.created[0]
	if c["title"] != "backup.sh on web01 fails: disk full" {
		t.Errorf("title = %v", c["title"])
	}
	labels, _ := json.Marshal(c["labels"])
	if string(labels) != `["log-review","maintenance","P2 High","web"]` {
		t.Errorf("labels = %s", labels)
	}
	body := c["body"].(string)
	for _, want := range []string{"## Context", "## Steps", "## Done when", "Free space on the target.", "web01/journald.log:20", "https://logs.example.com/view/2026-12-10/web01/journald.log"} {
		if !strings.Contains(body, want) {
			t.Errorf("body misses %q:\n%s", want, body)
		}
	}
	if gh.auth[0] != "Bearer test-token" {
		t.Errorf("auth header = %q", gh.auth[0])
	}

	// Running the same day again changes nothing.
	if note, _ := a.syncIssues(ctx, report("2026-12-10", backupIssue("backup.sh on web01 fails: disk full", ""))); !strings.Contains(note, "skipped") {
		t.Errorf("same day again: %q", note)
	}

	// Day 2: still open under a new title, matched through previous_title.
	note, err = a.syncIssues(ctx, report("2026-12-11", backupIssue("Backups on web01 fail: target full", "backup.sh on web01 fails: disk full")))
	if err != nil || len(gh.created) != 1 || len(gh.comments["1"]) != 1 {
		t.Fatalf("day 2: %q, %v, created %d, comments %v", note, err, len(gh.created), gh.comments)
	}
	if !strings.Contains(gh.comments["1"][0], "Still open in the review of 2026-12-11") || !strings.Contains(gh.comments["1"][0], "Now titled: Backups on web01 fail") {
		t.Errorf("comment = %s", gh.comments["1"][0])
	}

	// Day 3: no longer reported, last comment, nothing tracked, not closed.
	note, err = a.syncIssues(ctx, report("2026-12-12"))
	if err != nil || !strings.Contains(note, "1 no longer reported") || len(gh.comments["1"]) != 2 {
		t.Fatalf("day 3: %q, %v, %v", note, err, gh.comments)
	}
	if st := a.st.issueState(); len(st.Tracked) != 0 || st.LastDay != "2026-12-12" {
		t.Errorf("state = %+v", st)
	}

	// An older day is not synced.
	if note, _ := a.syncIssues(ctx, report("2026-12-09", backupIssue("x", ""))); !strings.Contains(note, "skipped") || len(gh.created) != 1 {
		t.Errorf("older day: %q, created %d", note, len(gh.created))
	}
}

func TestGitHubClosedIssueStaysQuiet(t *testing.T) {
	a, gh := newGitHubTestApp(t)
	ctx := context.Background()
	if _, err := a.syncIssues(ctx, report("2026-12-10", backupIssue("disk full", ""))); err != nil {
		t.Fatal(err)
	}
	gh.closed["1"] = true
	if _, err := a.syncIssues(ctx, report("2026-12-11", backupIssue("disk full", "disk full"))); err != nil {
		t.Fatal(err)
	}
	if _, err := a.syncIssues(ctx, report("2026-12-12")); err != nil {
		t.Fatal(err)
	}
	if len(gh.created) != 1 || len(gh.comments["1"]) != 0 {
		t.Errorf("closed issue: created %d, comments %v", len(gh.created), gh.comments)
	}
}

func TestGitHubErrorDoesNotFailTheRun(t *testing.T) {
	fake := &fakeClaude{script: []fakeTurn{{tool: "submit_report", input: goodReport}}}
	a, _ := newTestApp(t, fake)
	gh := &fakeGitHub{comments: map[string][]string{}, closed: map[string]bool{}, failPost: true}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	a.cfg.GitHub = githubConfig{Repo: "owner/homelab", Token: "t", API: srv.URL, MinSeverity: "high"}
	if _, err := a.startRun(testDay, "manual"); err != nil {
		t.Fatal(err)
	}
	run := waitIdle(t, a)
	if run.Status != "complete" || !strings.Contains(run.Message, "HTTP 403") {
		t.Errorf("run = %+v", run)
	}
	if st := a.st.issueState(); st.LastDay != "" {
		t.Errorf("a failed sync must not mark the day as synced: %+v", st)
	}
}

func TestGitHubConfig(t *testing.T) {
	t.Setenv("LOGS_ANALYZE_GITHUB_REPO", "owner/homelab")
	t.Setenv("LOGS_ANALYZE_GITHUB_TOKEN", "x")
	t.Setenv("LOGS_ANALYZE_GITHUB_LABELS", "log-review, maintenance,,")
	t.Setenv("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS", "critical=P1 Critical,high=P2 High")
	g, err := loadGitHubConfig()
	if err != nil || !g.enabled() || len(g.Labels) != 2 || g.SeverityLabels["high"] != "P2 High" || g.MinSeverity != "high" {
		t.Fatalf("%+v, %v", g, err)
	}
	t.Setenv("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS", "urgent=P1")
	if _, err := loadGitHubConfig(); err == nil {
		t.Error("unknown severity accepted")
	}
	t.Setenv("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS", "")
	t.Setenv("LOGS_ANALYZE_GITHUB_REPO", "not a repo")
	if _, err := loadGitHubConfig(); err == nil {
		t.Error("bad repo accepted")
	}
}
