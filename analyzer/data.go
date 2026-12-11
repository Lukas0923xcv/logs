package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
)

// The archive layout is written by the collector:
//   raw/YYYY/MM/DD/<host>/<source>.log
//   manifests/YYYY/YYYY-MM-DD.json
// Every file is opened through an os.Root, so no name can lead outside the
// data directory, symlinks included.

var (
	dayRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,200}$`)
)

func validDay(s string) bool  { return dayRe.MatchString(s) }
func validName(s string) bool { return nameRe.MatchString(s) && !strings.Contains(s, "..") }

func rawDayPath(day string) string {
	return path.Join("raw", day[0:4], day[5:7], day[8:10])
}

type Source struct {
	Name     string `json:"name"`
	File     string `json:"file"`
	Bytes    int64  `json:"bytes"`
	Lines    int64  `json:"lines"`
	Errors   int64  `json:"errors"`
	Warnings int64  `json:"warnings"`
	OK       bool   `json:"ok"`
	Msg      string `json:"msg"`
}

type Host struct {
	Status  string   `json:"status"`
	Origin  string   `json:"origin"`
	Error   string   `json:"error"`
	Sources []Source `json:"sources"`
}

type Manifest struct {
	Version int             `json:"version"`
	Day     string          `json:"day"`
	Hosts   map[string]Host `json:"hosts"`
}

type archive struct {
	root *os.Root
}

func openArchive(dir string) (*archive, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}
	return &archive{root: r}, nil
}

func (a *archive) manifest(day string) (*Manifest, error) {
	f, err := a.root.Open(path.Join("manifests", day[0:4], day+".json"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", day, err)
	}
	return &m, nil
}

func (a *archive) hasRaw(day string) bool {
	st, err := a.root.Stat(rawDayPath(day))
	return err == nil && st.IsDir()
}

// rawDays returns the days that have a manifest and a raw directory, newest
// first. Archived days are left out: their logs are inside a .tar.zst.
func (a *archive) rawDays() ([]string, error) {
	years, err := fs.ReadDir(a.root.FS(), "manifests")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // nothing collected yet
	}
	if err != nil {
		return nil, err
	}
	var days []string
	for _, y := range years {
		if !y.IsDir() || len(y.Name()) != 4 {
			continue
		}
		files, err := fs.ReadDir(a.root.FS(), path.Join("manifests", y.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			day, ok := strings.CutSuffix(f.Name(), ".json")
			if ok && validDay(day) && a.hasRaw(day) {
				days = append(days, day)
			}
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	return days, nil
}

// sourceFiles lists host → log files present in the raw directory of a day.
func (a *archive) sourceFiles(day string) (map[string][]fs.FileInfo, error) {
	base := rawDayPath(day)
	hosts, err := fs.ReadDir(a.root.FS(), base)
	if err != nil {
		return nil, err
	}
	out := map[string][]fs.FileInfo{}
	for _, h := range hosts {
		if !h.IsDir() || !validName(h.Name()) {
			continue
		}
		files, err := fs.ReadDir(a.root.FS(), path.Join(base, h.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if !f.Type().IsRegular() || !validName(f.Name()) {
				continue
			}
			if info, err := f.Info(); err == nil {
				out[h.Name()] = append(out[h.Name()], info)
			}
		}
	}
	return out, nil
}

var errBadName = errors.New("host and source must be names from list_sources")

func (a *archive) openSource(day, host, file string) (*os.File, error) {
	if !validDay(day) || !validName(host) || !validName(file) {
		return nil, errBadName
	}
	f, err := a.root.Open(path.Join(rawDayPath(day), host, file))
	if err != nil {
		return nil, fmt.Errorf("%s/%s does not exist on %s", host, file, day)
	}
	return f, nil
}

// maxLine is the longest line kept; the rest of a longer line is skipped.
const maxLine = 4096

// eachLine calls fn for every line (1-based number, without the line end).
// fn returns false to stop.
func eachLine(r io.Reader, fn func(n int64, line []byte) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var n int64
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) == 0 && err == io.EOF {
			return nil
		}
		line := chunk
		if errors.Is(err, bufio.ErrBufferFull) {
			line = append([]byte(nil), chunk...)
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
		}
		if err != nil && err != io.EOF && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
		n++
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > maxLine {
			line = line[:maxLine]
		}
		if !fn(n, line) {
			return nil
		}
		if err == io.EOF {
			return nil
		}
	}
}

// The words the collector counts in the manifest, plus "failed" and
// "failure", which many services use without the word "error".
var (
	errorWordRe = regexp.MustCompile(`(?i)\b(?:error|fatal|panic|crit|critical|emerg|failed|failure)\b`)
	warnWordRe  = regexp.MustCompile(`(?i)\b(?:warn|warning)\b`)
)

func lineLevel(line []byte) byte {
	switch {
	case errorWordRe.Match(line):
		return 'E'
	case warnWordRe.Match(line):
		return 'W'
	}
	return 0
}

// Normalising a line to a pattern: timestamps, numbers, hex ids and
// addresses become placeholders, so repeats of one message count as one.
var normRes = []struct {
	re  *regexp.Regexp
	rep string
}{
	{regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`), "<uuid>"},
	{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`), "<ip>"},
	{regexp.MustCompile(`\b[0-9a-fA-F]{8,}\b`), "<hex>"},
	{regexp.MustCompile(`\d+`), "#"},
	{regexp.MustCompile(`\s+`), " "},
}

func normalize(line string) string {
	for _, n := range normRes {
		line = n.re.ReplaceAllString(line, n.rep)
	}
	if len(line) > 300 {
		line = line[:300]
	}
	return line
}

// messagePart skips the usual "timestamp host unit[pid]:" prefix of a journal
// line, so the pattern is built from the message.
func messagePart(line string) string {
	if i := strings.Index(line, "]: "); i >= 0 && i < 120 {
		return line[i+3:]
	}
	if i := strings.Index(line, ": "); i >= 0 && i < 80 {
		return line[i+2:]
	}
	return line
}

type pattern struct {
	Level       byte
	Count       int64
	First, Last int64
	Sample      string
}

type sourceDigest struct {
	Host, File      string
	Bytes, Lines    int64
	Errors, Warns   int64
	Patterns        []*pattern
	PatternsDropped int64 // lines whose pattern did not fit
}

const maxPatternsPerFile = 3000

func digestFile(r io.Reader, red *redactor) (*sourceDigest, error) {
	d := &sourceDigest{}
	byKey := map[string]*pattern{}
	err := eachLine(r, func(n int64, line []byte) bool {
		d.Lines = n
		d.Bytes += int64(len(line)) + 1
		lvl := lineLevel(line)
		if lvl == 0 {
			return true
		}
		if lvl == 'E' {
			d.Errors++
		} else {
			d.Warns++
		}
		s := string(line)
		key := string(lvl) + normalize(messagePart(s))
		p := byKey[key]
		if p == nil {
			if len(byKey) >= maxPatternsPerFile {
				d.PatternsDropped++
				return true
			}
			sample := red.apply(s)
			if len(sample) > 400 {
				sample = sample[:400] + "…"
			}
			p = &pattern{Level: lvl, First: n, Sample: sample}
			byKey[key] = p
		}
		p.Count++
		p.Last = n
		return true
	})
	for _, p := range byKey {
		d.Patterns = append(d.Patterns, p)
	}
	sort.Slice(d.Patterns, func(i, j int) bool {
		a, b := d.Patterns[i], d.Patterns[j]
		if a.Level != b.Level {
			return a.Level == 'E'
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.First < b.First
	})
	return d, err
}

// buildDigest scans every source of the day and renders the error and
// warning patterns as text, within maxBytes.
func (a *archive) buildDigest(day string, red *redactor, maxBytes int) (string, error) {
	files, err := a.sourceFiles(day)
	if err != nil {
		return "", err
	}
	var digests []*sourceDigest
	hosts := make([]string, 0, len(files))
	for h := range files {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	for _, h := range hosts {
		infos := files[h]
		sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
		for _, info := range infos {
			f, err := a.openSource(day, h, info.Name())
			if err != nil {
				continue
			}
			d, err := digestFile(f, red)
			f.Close()
			if err != nil {
				return "", fmt.Errorf("%s/%s: %w", h, info.Name(), err)
			}
			d.Host, d.File = h, info.Name()
			digests = append(digests, d)
		}
	}
	for _, limit := range []int{40, 20, 10, 5, 2} {
		text := renderDigest(digests, limit)
		if len(text) <= maxBytes || limit == 2 {
			if len(text) > maxBytes {
				text = text[:maxBytes] + "\n[digest cut at its size limit; use grep for the rest]\n"
			}
			return text, nil
		}
	}
	return "", nil
}

func renderDigest(ds []*sourceDigest, limit int) string {
	var b strings.Builder
	for _, d := range ds {
		fmt.Fprintf(&b, "## %s/%s: %d lines, %d error lines, %d warning lines, %d distinct patterns\n",
			d.Host, d.File, d.Lines, d.Errors, d.Warns, len(d.Patterns))
		for i, p := range d.Patterns {
			if i == limit {
				fmt.Fprintf(&b, "  … %d more patterns, not shown\n", len(d.Patterns)-limit)
				break
			}
			fmt.Fprintf(&b, "  [%c] %dx, lines %d-%d: %s\n", p.Level, p.Count, p.First, p.Last, p.Sample)
		}
		if d.PatternsDropped > 0 {
			fmt.Fprintf(&b, "  … %d more error/warning lines with patterns beyond the first %d\n", d.PatternsDropped, maxPatternsPerFile)
		}
	}
	return b.String()
}
