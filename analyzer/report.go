package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Report is what one review of a day produces. It is stored as
// reports/YYYY-MM-DD.json in the state directory.
type Report struct {
	Day         string        `json:"day"`
	Status      string        `json:"status"` // complete | incomplete
	GeneratedAt time.Time     `json:"generated_at"`
	Trigger     string        `json:"trigger"` // scheduled | manual
	Model       string        `json:"model"`
	ServedBy    []string      `json:"served_by,omitempty"` // models that answered, when a fallback took over
	Effort      string        `json:"effort"`
	Summary     string        `json:"summary"`
	Issues      []Issue       `json:"issues"`
	Resolved    []Resolved    `json:"resolved"`
	Usage       Usage         `json:"usage"`
	Requests    int           `json:"requests"`
	ToolCalls   int           `json:"tool_calls"`
	Duration    time.Duration `json:"duration"`
	Notes       []string      `json:"notes,omitempty"`
}

type Issue struct {
	Title         string     `json:"title"`
	Severity      string     `json:"severity"` // critical | high | medium | low
	Status        string     `json:"status"`   // unresolved | unclear
	Hosts         []string   `json:"hosts"`
	Occurrences   int64      `json:"occurrences"`
	FirstSeen     string     `json:"first_seen"`
	LastSeen      string     `json:"last_seen"`
	Explanation   string     `json:"explanation"`
	Suggestion    string     `json:"suggestion"`
	Evidence      []Evidence `json:"evidence"`
	PreviousTitle string     `json:"previous_title"`
	OpenSince     string     `json:"open_since"` // set by us, not by the model
}

type Evidence struct {
	Host   string `json:"host"`
	Source string `json:"source"`
	Line   int64  `json:"line"`
	Text   string `json:"text"`
}

type Resolved struct {
	Title       string   `json:"title"`
	Hosts       []string `json:"hosts"`
	Explanation string   `json:"explanation"`
}

type Usage struct {
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	CostUSD    float64 `json:"cost_usd"`
}

var severities = map[string]int{"critical": 0, "high": 1, "medium": 2, "low": 3}

// submittedReport is the input of the submit_report tool.
type submittedReport struct {
	Summary  string     `json:"summary"`
	Issues   []Issue    `json:"issues"`
	Resolved []Resolved `json:"resolved"`
}

// parseSubmitted checks the model's report strictly: unknown fields, missing
// fields and values outside the enums are errors the model gets back.
func parseSubmitted(raw string) (*submittedReport, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var s submittedReport
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("not valid JSON for this schema: %v", err)
	}
	if strings.TrimSpace(s.Summary) == "" {
		return nil, fmt.Errorf("summary is empty")
	}
	if len(s.Issues) > 50 || len(s.Resolved) > 50 {
		return nil, fmt.Errorf("at most 50 issues and 50 resolved items")
	}
	for i := range s.Issues {
		is := &s.Issues[i]
		if strings.TrimSpace(is.Title) == "" {
			return nil, fmt.Errorf("issue %d has no title", i+1)
		}
		if _, ok := severities[is.Severity]; !ok {
			return nil, fmt.Errorf("issue %d: severity must be critical, high, medium or low", i+1)
		}
		if is.Status != "unresolved" && is.Status != "unclear" {
			return nil, fmt.Errorf("issue %d: status must be unresolved or unclear", i+1)
		}
		if len(is.Evidence) > 8 {
			is.Evidence = is.Evidence[:8]
		}
		for _, e := range is.Evidence {
			if !validName(e.Host) || !validName(e.Source) {
				return nil, fmt.Errorf("issue %d: evidence host and source must be names from list_sources", i+1)
			}
		}
		is.OpenSince = ""
	}
	return &s, nil
}

var reportSchema = map[string]any{
	"summary": map[string]any{"type": "string", "description": "Two to five sentences for the operator: overall state of the day and the most important open problems."},
	"issues": map[string]any{
		"type":        "array",
		"description": "Problems that were not resolved by the end of the day, or whose outcome is unclear. Empty if there are none.",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":          map[string]any{"type": "string", "description": "Short, specific, e.g. 'backup.service fails on db01: disk full'"},
				"severity":       map[string]any{"type": "string", "enum": []string{"critical", "high", "medium", "low"}},
				"status":         map[string]any{"type": "string", "enum": []string{"unresolved", "unclear"}},
				"hosts":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"occurrences":    map[string]any{"type": "integer"},
				"first_seen":     map[string]any{"type": "string", "description": "Timestamp from the log line, as written there"},
				"last_seen":      map[string]any{"type": "string"},
				"explanation":    map[string]any{"type": "string", "description": "What happened and why you think it was not resolved"},
				"suggestion":     map[string]any{"type": "string", "description": "What the operator should check or do"},
				"evidence":       map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"host": map[string]any{"type": "string"}, "source": map[string]any{"type": "string", "description": "File name from list_sources"}, "line": map[string]any{"type": "integer"}, "text": map[string]any{"type": "string"}}, "required": []string{"host", "source", "line", "text"}, "additionalProperties": false}},
				"previous_title": map[string]any{"type": "string", "description": "Exact title of the matching issue from the previous report, or empty if it is new"},
			},
			"required":             []string{"title", "severity", "status", "hosts", "occurrences", "first_seen", "last_seen", "explanation", "suggestion", "evidence", "previous_title"},
			"additionalProperties": false,
		},
	},
	"resolved": map[string]any{
		"type":        "array",
		"description": "Notable problems of the day that did recover (briefly), so the operator knows they were checked.",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":       map[string]any{"type": "string"},
				"hosts":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"explanation": map[string]any{"type": "string"},
			},
			"required":             []string{"title", "hosts", "explanation"},
			"additionalProperties": false,
		},
	},
}
