package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// store keeps everything the analyzer writes in one directory:
//
//	settings.json        settings from the web UI
//	state.json           date of the last scheduled run
//	runs.json            the last 200 runs
//	reports/<day>.json   one report per reviewed day
type store struct {
	dir string
	mu  sync.Mutex
}

// Run is one entry of the run history.
type Run struct {
	ID       int64     `json:"id"`
	Day      string    `json:"day"`
	Trigger  string    `json:"trigger"`
	Model    string    `json:"model"`
	Effort   string    `json:"effort"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Status   string    `json:"status"` // complete | incomplete | failed | skipped | cancelled
	Message  string    `json:"message"`
	Issues   int       `json:"issues"`
	CostUSD  float64   `json:"cost_usd"`
}

type schedState struct {
	LastScheduled string `json:"last_scheduled"` // YYYY-MM-DD of the last scheduled attempt
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "reports"), 0o750); err != nil {
		return nil, fmt.Errorf("state directory %s: %w", dir, err)
	}
	return &store{dir: dir}, nil
}

func (s *store) readJSON(name string, v any) error {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSON replaces the file atomically.
func (s *store) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, name)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func (s *store) settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := defaultSettings()
	if err := s.readJSON("settings.json", &st); err != nil || st.validate() != nil {
		return defaultSettings()
	}
	return st
}

func (s *store) saveSettings(st Settings) error {
	if err := st.validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeJSON("settings.json", st)
}

func (s *store) schedState() schedState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st schedState
	_ = s.readJSON("state.json", &st)
	return st
}

func (s *store) saveSchedState(st schedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeJSON("state.json", st)
}

func (s *store) runs() []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	var runs []Run
	_ = s.readJSON("runs.json", &runs)
	return runs
}

// putRun adds the run or replaces the entry with the same ID. Newest first.
func (s *store) putRun(r Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var runs []Run
	_ = s.readJSON("runs.json", &runs)
	replaced := false
	for i := range runs {
		if runs[i].ID == r.ID {
			runs[i], replaced = r, true
		}
	}
	if !replaced {
		runs = append([]Run{r}, runs...)
	}
	if len(runs) > 200 {
		runs = runs[:200]
	}
	return s.writeJSON("runs.json", runs)
}

func (s *store) report(day string) (*Report, error) {
	if !validDay(day) {
		return nil, fs.ErrNotExist
	}
	var r Report
	if err := s.readJSON(filepath.Join("reports", day+".json"), &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *store) saveReport(r *Report) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeJSON(filepath.Join("reports", r.Day+".json"), r)
}

// reportDays lists the days with a report, newest first.
func (s *store) reportDays() []string {
	entries, err := os.ReadDir(filepath.Join(s.dir, "reports"))
	if err != nil {
		return nil
	}
	var days []string
	for _, e := range entries {
		if d, ok := strings.CutSuffix(e.Name(), ".json"); ok && validDay(d) {
			days = append(days, d)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	return days
}

// previousReport is the newest report of a day before the given one.
func (s *store) previousReport(day string) *Report {
	for _, d := range s.reportDays() {
		if d < day {
			if r, err := s.report(d); err == nil {
				return r
			}
		}
	}
	return nil
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }
