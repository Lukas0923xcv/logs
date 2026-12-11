package main

import "regexp"

// redactor masks values that look like secrets before any log text is sent
// to the API. It is a safety net for the obvious cases, not a guarantee.
type redactor struct {
	on bool
}

var redactRes = []struct {
	re  *regexp.Regexp
	rep string
}{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----.*`), "<redacted private key>"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "$1 <redacted>"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]+`), "<redacted jwt>"},
	{regexp.MustCompile(`([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`), "$1<redacted>@"},
	{regexp.MustCompile(`(?i)\b((?:password|passwd|pwd|pass|secret|token|api[_-]?key|apikey|access[_-]?key|client[_-]?secret|auth|session(?:id)?|cookie|sig|signature)["']?\s*[=:]\s*["']?)[^\s"'&,;]{3,}`), "${1}<redacted>"},
	{regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|xox[abpr]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|glpat-[A-Za-z0-9_-]{20,})\b`), "<redacted key>"},
}

func (r *redactor) apply(s string) string {
	if r == nil || !r.on {
		return s
	}
	for _, x := range redactRes {
		s = x.re.ReplaceAllString(s, x.rep)
	}
	return s
}
