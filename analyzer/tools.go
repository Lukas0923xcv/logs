package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const toolOutputMax = 16 << 10

// dayTools answers the model's tool calls for one day of the archive. Every
// line it returns goes through the redactor.
type dayTools struct {
	arc *archive
	day string
	red *redactor
	man *Manifest
}

func (t *dayTools) definitions() []toolDef {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	integer := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	return []toolDef{
		{
			Name:        "list_sources",
			Description: "List the hosts of the day with their collection status and every log source (file) with size, line count and error/warning line counts.",
			Properties:  map[string]any{},
		},
		{
			Name: "grep",
			Description: "Search one log source for lines that contain a text (case-insensitive) or match a regular expression (RE2 syntax). " +
				"Returns matching lines with their line numbers, optionally with context lines. Use it to find out whether a failure recovered later " +
				"(e.g. a later 'Started', 'succeeded', 'connected' line) or kept happening until the end of the day.",
			Properties: map[string]any{
				"host":        str("Host name from list_sources"),
				"source":      str("File name from list_sources, e.g. journald.log"),
				"pattern":     str("Text or regular expression to look for"),
				"regex":       map[string]any{"type": "boolean", "description": "Treat pattern as a regular expression"},
				"from_line":   integer("Start searching at this line number (default 1)"),
				"max_matches": integer("At most this many matches (default 40, max 100)"),
				"context":     integer("Lines of context before and after each match (default 0, max 5)"),
			},
			Required: []string{"host", "source", "pattern"},
		},
		{
			Name:        "read_lines",
			Description: "Read a range of lines from one log source, e.g. around a match or the last lines of the day.",
			Properties: map[string]any{
				"host":   str("Host name from list_sources"),
				"source": str("File name from list_sources"),
				"start":  integer("First line number (1-based). Negative values count from the end: -50 means the last 50 lines."),
				"count":  integer("Number of lines (default 50, max 200)"),
			},
			Required: []string{"host", "source", "start"},
		},
		{
			Name: "submit_report",
			Description: "Submit the finished review. Call it exactly once, at the end. Its input is shown to the operator as the report of the day; " +
				"keep the evidence to the lines that prove the point.",
			Properties: reportSchema,
			Required:   []string{"summary", "issues", "resolved"},
		},
	}
}

type toolDef struct {
	Name, Description string
	Properties        map[string]any
	Required          []string
}

func decodeStrict(raw string, v any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid input: %v", err)
	}
	return nil
}

// run executes one investigative tool. The returned error text goes back to
// the model as an error result.
func (t *dayTools) run(ctx context.Context, name, input string) (string, error) {
	switch name {
	case "list_sources":
		return t.listSources()
	case "grep":
		var in struct {
			Host, Source, Pattern string
			Regex                 bool
			FromLine              int64 `json:"from_line"`
			MaxMatches            int   `json:"max_matches"`
			Context               int
		}
		if err := decodeStrict(input, &in); err != nil {
			return "", err
		}
		return t.grep(ctx, in.Host, in.Source, in.Pattern, in.Regex, in.FromLine, in.MaxMatches, in.Context)
	case "read_lines":
		var in struct {
			Host, Source string
			Start        int64
			Count        int64
		}
		if err := decodeStrict(input, &in); err != nil {
			return "", err
		}
		return t.readLines(ctx, in.Host, in.Source, in.Start, in.Count)
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func (t *dayTools) listSources() (string, error) {
	files, err := t.arc.sourceFiles(t.day)
	if err != nil {
		return "", fmt.Errorf("cannot list the raw directory of %s", t.day)
	}
	names := map[string]bool{}
	for h := range files {
		names[h] = true
	}
	if t.man != nil {
		for h := range t.man.Hosts {
			names[h] = true
		}
	}
	hosts := make([]string, 0, len(names))
	for h := range names {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	var b strings.Builder
	for _, h := range hosts {
		var mh Host
		if t.man != nil {
			mh = t.man.Hosts[h]
		}
		fmt.Fprintf(&b, "%s: status %s", h, orDash(mh.Status))
		if mh.Origin != "" {
			fmt.Fprintf(&b, ", via %s", mh.Origin)
		}
		if mh.Error != "" {
			fmt.Fprintf(&b, ", collector error: %s", t.red.apply(mh.Error))
		}
		b.WriteString("\n")
		bySrc := map[string]Source{}
		for _, s := range mh.Sources {
			bySrc[s.File] = s
			if !s.OK && s.Msg != "" {
				fmt.Fprintf(&b, "  %s: not collected: %s\n", s.File, t.red.apply(s.Msg))
			}
		}
		infos := files[h]
		sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
		for _, fi := range infos {
			s := bySrc[fi.Name()]
			fmt.Fprintf(&b, "  %s: %d bytes, %d lines, %d error lines, %d warning lines\n", fi.Name(), fi.Size(), s.Lines, s.Errors, s.Warnings)
		}
	}
	return b.String(), nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (t *dayTools) grep(ctx context.Context, host, source, pat string, isRegex bool, from int64, maxMatches, ctxLines int) (string, error) {
	if pat == "" {
		return "", fmt.Errorf("pattern is empty")
	}
	var re *regexp.Regexp
	var err error
	if isRegex {
		re, err = regexp.Compile("(?i)" + pat)
	} else {
		re, err = regexp.Compile("(?i)" + regexp.QuoteMeta(pat))
	}
	if err != nil {
		return "", fmt.Errorf("bad regular expression: %v", err)
	}
	maxMatches = clamp(maxMatches, 40, 1, 100)
	ctxLines = clamp(ctxLines, 0, 0, 5)
	f, err := t.arc.openSource(t.day, host, source)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var b strings.Builder
	type held struct {
		n    int64
		line string
	}
	var before []held
	var after int
	var lastPrinted, matches, total int64
	stopped := int64(0)
	emit := func(n int64, line string) {
		if n <= lastPrinted {
			return
		}
		if lastPrinted > 0 && n > lastPrinted+1 && ctxLines > 0 {
			b.WriteString("--\n")
		}
		fmt.Fprintf(&b, "%d: %s\n", n, truncate(t.red.apply(line), 500))
		lastPrinted = n
	}
	err = eachLine(f, func(n int64, line []byte) bool {
		total = n
		if n%50000 == 0 && ctx.Err() != nil {
			return false
		}
		if n < from {
			return true
		}
		if re.Match(line) {
			if matches == int64(maxMatches) || b.Len() > toolOutputMax {
				stopped = n
				return false
			}
			matches++
			for _, h := range before {
				emit(h.n, h.line)
			}
			before = before[:0]
			emit(n, string(line))
			after = ctxLines
			return true
		}
		if after > 0 {
			emit(n, string(line))
			after--
			return true
		}
		if ctxLines > 0 {
			before = append(before, held{n, string(line)})
			if len(before) > ctxLines {
				before = before[1:]
			}
		}
		return true
	})
	if err != nil {
		return "", fmt.Errorf("reading %s/%s: %v", host, source, err)
	}
	switch {
	case stopped > 0:
		fmt.Fprintf(&b, "[stopped after %d matches; more matches from line %d on: call grep again with from_line=%d]\n", matches, stopped, stopped)
	case matches == 0:
		fmt.Fprintf(&b, "no match in %d lines\n", total)
	default:
		fmt.Fprintf(&b, "[%d matches, file has %d lines]\n", matches, total)
	}
	return b.String(), nil
}

func (t *dayTools) readLines(ctx context.Context, host, source string, start, count int64) (string, error) {
	count = int64(clamp(int(count), 50, 1, 200))
	if start < 0 {
		// Count from the end: one pass to find the number of lines.
		f, err := t.arc.openSource(t.day, host, source)
		if err != nil {
			return "", err
		}
		var total int64
		err = eachLine(f, func(n int64, _ []byte) bool { total = n; return n%50000 != 0 || ctx.Err() == nil })
		f.Close()
		if err != nil {
			return "", err
		}
		start = max(total+start+1, 1)
	}
	if start == 0 {
		start = 1
	}
	f, err := t.arc.openSource(t.day, host, source)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var b strings.Builder
	var last int64
	err = eachLine(f, func(n int64, line []byte) bool {
		last = n
		if n < start {
			return n%50000 != 0 || ctx.Err() == nil
		}
		if n >= start+count || b.Len() > toolOutputMax {
			return false
		}
		fmt.Fprintf(&b, "%d: %s\n", n, truncate(t.red.apply(string(line)), 1000))
		return true
	})
	if err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return fmt.Sprintf("the file has only %d lines\n", last), nil
	}
	return b.String(), nil
}

func clamp(v, def, lo, hi int) int {
	if v == 0 {
		v = def
	}
	return min(max(v, lo), hi)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
