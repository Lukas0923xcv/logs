package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// GitHub issues: after a review, every open problem at or above a minimum
// severity gets an issue in one repository. A problem that stays open on
// the next days gets a comment instead of a second issue; one that is no
// longer reported gets a final comment. Issues are never closed here: the
// operator decides whether a problem is fixed.

type githubConfig struct {
	Repo           string            // owner/name; empty = off
	Token          string            // fine-grained token with Issues read and write on Repo
	API            string            // https://api.github.com, other values only for tests
	Labels         []string          // added to every new issue
	SeverityLabels map[string]string // severity -> label, e.g. high -> "P2 High"
	HostLabels     map[string]string // host name in the archive -> label
	MinSeverity    string            // critical | high | medium | low
}

func (g githubConfig) enabled() bool { return g.Repo != "" && g.Token != "" }

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// splitList splits a comma separated list and drops empty entries. Labels
// may contain spaces ("P2 High"), so only commas separate.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitMap reads "key=value,key=value".
func splitMap(s string) (map[string]string, error) {
	m := map[string]string{}
	for _, p := range splitList(s) {
		k, v, ok := strings.Cut(p, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("%q is not key=value", p)
		}
		m[k] = v
	}
	return m, nil
}

func loadGitHubConfig() (githubConfig, error) {
	g := githubConfig{
		Repo:        strings.TrimSpace(os.Getenv("LOGS_ANALYZE_GITHUB_REPO")),
		Token:       strings.TrimSpace(os.Getenv("LOGS_ANALYZE_GITHUB_TOKEN")),
		API:         strings.TrimRight(envStr("LOGS_ANALYZE_GITHUB_API", "https://api.github.com"), "/"),
		Labels:      splitList(os.Getenv("LOGS_ANALYZE_GITHUB_LABELS")),
		MinSeverity: envStr("LOGS_ANALYZE_GITHUB_MIN_SEVERITY", "high"),
	}
	if g.Repo != "" && !repoRe.MatchString(g.Repo) {
		return g, fmt.Errorf("LOGS_ANALYZE_GITHUB_REPO must look like owner/name, got %q", g.Repo)
	}
	if _, ok := severities[g.MinSeverity]; !ok {
		return g, fmt.Errorf("LOGS_ANALYZE_GITHUB_MIN_SEVERITY must be critical, high, medium or low, got %q", g.MinSeverity)
	}
	var err error
	if g.SeverityLabels, err = splitMap(os.Getenv("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS")); err != nil {
		return g, fmt.Errorf("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS: %v", err)
	}
	for k := range g.SeverityLabels {
		if _, ok := severities[k]; !ok {
			return g, fmt.Errorf("LOGS_ANALYZE_GITHUB_SEVERITY_LABELS: unknown severity %q", k)
		}
	}
	if g.HostLabels, err = splitMap(os.Getenv("LOGS_ANALYZE_GITHUB_HOST_LABELS")); err != nil {
		return g, fmt.Errorf("LOGS_ANALYZE_GITHUB_HOST_LABELS: %v", err)
	}
	return g, nil
}

// issueState is issues.json in the state directory.
type issueState struct {
	LastDay string         `json:"last_day"` // newest day whose report was synced
	Tracked []trackedIssue `json:"tracked"`
}

type trackedIssue struct {
	Title   string `json:"title"`  // title of the problem in the newest report
	Number  int    `json:"number"` // GitHub issue number
	URL     string `json:"url"`
	Opened  string `json:"opened"`   // day of the report that opened it
	LastDay string `json:"last_day"` // newest day it was reported open
	Closed  bool   `json:"closed"`   // closed on GitHub by someone
}

func (s *store) issueState() issueState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st issueState
	_ = s.readJSON("issues.json", &st)
	return st
}

func (s *store) saveIssueState(st issueState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeJSON("issues.json", st)
}

type githubClient struct {
	cfg  githubConfig
	http *http.Client
}

func newGitHubClient(cfg githubConfig) *githubClient {
	return &githubClient{cfg: cfg, http: &http.Client{Timeout: 20 * time.Second}}
}

func (c *githubClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.API+"/repos/"+c.cfg.Repo+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "logs-analyze/"+version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, truncate(e.Message, 200))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type ghIssue struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

func (c *githubClient) create(ctx context.Context, title, body string, labels []string) (ghIssue, error) {
	var out ghIssue
	err := c.do(ctx, "POST", "/issues", map[string]any{"title": title, "body": body, "labels": labels}, &out)
	return out, err
}

func (c *githubClient) get(ctx context.Context, n int) (ghIssue, error) {
	var out ghIssue
	err := c.do(ctx, "GET", fmt.Sprintf("/issues/%d", n), nil, &out)
	return out, err
}

func (c *githubClient) comment(ctx context.Context, n int, body string) error {
	return c.do(ctx, "POST", fmt.Sprintf("/issues/%d/comments", n), map[string]any{"body": body}, nil)
}

// syncIssues brings the GitHub issues in line with a new report and returns
// a short note for the run history ("" when there was nothing to do).
// Errors stop the sync but never fail the review: the report is saved
// before this runs.
func (a *app) syncIssues(ctx context.Context, rep *Report) (string, error) {
	g := a.cfg.GitHub
	if !g.enabled() {
		return "", nil
	}
	st := a.st.issueState()
	if rep.Day <= st.LastDay {
		return fmt.Sprintf("GitHub: skipped, %s is not newer than %s", rep.Day, st.LastDay), nil
	}
	c := newGitHubClient(g)
	minRank := severities[g.MinSeverity]
	var opened, updated, gone int

	remaining := st.Tracked
	var next []trackedIssue
	save := func() error {
		st.Tracked = append(append([]trackedIssue(nil), next...), remaining...)
		return a.st.saveIssueState(st)
	}
	for _, is := range rep.Issues {
		if severities[is.Severity] > minRank {
			continue
		}
		idx := -1
		for i, t := range remaining {
			if titleMatch(t.Title, is.PreviousTitle) || titleMatch(t.Title, is.Title) {
				idx = i
				break
			}
		}
		if idx >= 0 {
			t := remaining[idx]
			remaining = append(remaining[:idx:idx], remaining[idx+1:]...)
			if !t.Closed {
				gi, err := c.get(ctx, t.Number)
				if err != nil {
					next = append(next, t)
					_ = save()
					return summarize(opened, updated, gone), err
				}
				if gi.State == "closed" {
					t.Closed = true // closed by someone: keep quiet while the problem stays reported
				} else {
					if err := c.comment(ctx, t.Number, a.stillOpenComment(rep, is)); err != nil {
						next = append(next, t)
						_ = save()
						return summarize(opened, updated, gone), err
					}
					updated++
				}
			}
			t.Title, t.LastDay = is.Title, rep.Day
			next = append(next, t)
			if err := save(); err != nil {
				return summarize(opened, updated, gone), err
			}
			continue
		}
		gi, err := c.create(ctx, truncate(is.Title, 200), a.issueBody(rep, is), a.issueLabels(is))
		if err != nil {
			_ = save()
			return summarize(opened, updated, gone), err
		}
		opened++
		next = append(next, trackedIssue{Title: is.Title, Number: gi.Number, URL: gi.HTMLURL, Opened: rep.Day, LastDay: rep.Day})
		// Saved after every new issue, so a failure later on cannot lead
		// to the same issue being opened twice.
		if err := save(); err != nil {
			return summarize(opened, updated, gone), err
		}
	}
	// Tracked problems the new report no longer lists.
	for len(remaining) > 0 {
		t := remaining[0]
		if !t.Closed {
			msg := fmt.Sprintf("The review of %s no longer reports this problem (it recovered, or the review did not find it again). Close this issue once you have checked that it is fixed.\n\n%s", rep.Day, a.sourceNote(rep))
			if err := c.comment(ctx, t.Number, msg); err != nil {
				_ = save()
				return summarize(opened, updated, gone), err
			}
			gone++
		}
		remaining = remaining[1:]
	}
	st.LastDay = rep.Day
	if err := save(); err != nil {
		return summarize(opened, updated, gone), err
	}
	return summarize(opened, updated, gone), nil
}

func titleMatch(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && strings.EqualFold(a, b)
}

func summarize(opened, updated, gone int) string {
	return fmt.Sprintf("GitHub: %d opened, %d still open, %d no longer reported", opened, updated, gone)
}

func (a *app) issueLabels(is Issue) []string {
	g := a.cfg.GitHub
	seen := map[string]bool{}
	var out []string
	add := func(l string) {
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	for _, l := range g.Labels {
		add(l)
	}
	add(g.SeverityLabels[is.Severity])
	for _, h := range is.Hosts {
		add(g.HostLabels[h])
	}
	return out
}

func (a *app) sourceNote(rep *Report) string {
	model := rep.Model
	if len(rep.ServedBy) > 0 {
		model = strings.Join(rep.ServedBy, ", ")
	}
	return fmt.Sprintf("_Written by logs-analyze %s from the %s review of %s (%s, effort %s). The review can be wrong: check the evidence lines._", version, rep.Trigger, rep.Day, model, rep.Effort)
}

func (a *app) issueBody(rep *Report, is Issue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Context\n\n%s\n\n", strings.TrimSpace(is.Explanation))
	fmt.Fprintf(&b, "- Severity: %s (%s)\n", is.Severity, is.Status)
	if len(is.Hosts) > 0 {
		fmt.Fprintf(&b, "- Hosts: %s\n", strings.Join(is.Hosts, ", "))
	}
	fmt.Fprintf(&b, "- Day: %s, %d occurrence(s), first %s, last %s\n", rep.Day, is.Occurrences, is.FirstSeen, is.LastSeen)
	if is.OpenSince != "" && is.OpenSince != rep.Day {
		fmt.Fprintf(&b, "- Open since: %s\n", is.OpenSince)
	}
	b.WriteString("\n## Steps\n\n")
	b.WriteString(strings.TrimSpace(is.Suggestion) + "\n")
	b.WriteString(a.evidenceBlock(rep.Day, is))
	b.WriteString("\n## Done when\n\nThe evening review no longer reports the problem and you have checked the cause.\n\n")
	b.WriteString(a.sourceNote(rep) + "\n")
	return b.String()
}

func (a *app) stillOpenComment(rep *Report, is Issue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Still open in the review of %s: %d occurrence(s), first %s, last %s.", rep.Day, is.Occurrences, is.FirstSeen, is.LastSeen)
	if !titleMatch(is.Title, is.PreviousTitle) && is.PreviousTitle != "" {
		fmt.Fprintf(&b, " Now titled: %s.", is.Title)
	}
	b.WriteString("\n\n" + strings.TrimSpace(is.Explanation) + "\n")
	b.WriteString(a.evidenceBlock(rep.Day, is))
	b.WriteString("\n" + a.sourceNote(rep) + "\n")
	return b.String()
}

func (a *app) evidenceBlock(day string, is Issue) string {
	if len(is.Evidence) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nEvidence:\n\n")
	for _, e := range is.Evidence {
		ref := fmt.Sprintf("%s/%s:%d", e.Host, e.Source, e.Line)
		if u := a.filterURL(day, e.Host, e.Source, e.Text); u != "" {
			ref = fmt.Sprintf("[%s](%s)", ref, u)
		}
		fmt.Fprintf(&b, "- %s\n  ```\n  %s\n  ```\n", ref, strings.ReplaceAll(strings.ReplaceAll(truncate(e.Text, 500), "\n", " "), "```", "'''"))
	}
	return b.String()
}
