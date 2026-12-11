package main

import (
	"fmt"
	"regexp"
)

// Settings are changed in the web UI and stored in settings.json.
type Settings struct {
	ScheduleEnabled bool    `json:"schedule_enabled"`
	ScheduleTime    string  `json:"schedule_time"` // HH:MM, server time zone
	Model           string  `json:"model"`
	Effort          string  `json:"effort"`
	MaxCostUSD      float64 `json:"max_cost_usd"` // per run, estimated from token usage
	MaxTurns        int     `json:"max_turns"`
	Redact          bool    `json:"redact"`
	DigestKB        int     `json:"digest_kb"`
}

func defaultSettings() Settings {
	return Settings{
		ScheduleEnabled: true,
		ScheduleTime:    "20:00",
		Model:           "claude-opus-5-5",
		Effort:          "high",
		MaxCostUSD:      2,
		MaxTurns:        60,
		Redact:          true,
		DigestKB:        200,
	}
}

type modelInfo struct {
	ID    string
	Name  string
	Note  string
	Price price // USD per million tokens
	// Fallback: the API may retry a request that the model's safety
	// classifiers declined on another model (server-side fallbacks).
	Fallback bool
}

type price struct {
	In, Out, CacheRead float64
	// Haiku 5.5 costs more for prompts above 100K tokens.
	LongIn, LongOut float64
}

// models are the choices offered in the settings. Prices are the public list
// prices at the time of writing; the UI calls the cost an estimate.
var models = []modelInfo{
	{ID: "claude-fable-5-2", Name: "Claude Fable 5.2", Note: "most capable, most expensive", Price: price{In: 8, Out: 40, CacheRead: 0.20}, Fallback: true},
	{ID: "claude-opus-5-5", Name: "Claude Opus 5.5", Note: "recommended", Price: price{In: 4, Out: 20, CacheRead: 0.20}, Fallback: true},
	{ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", Note: "half the price of Opus", Price: price{In: 2, Out: 10, CacheRead: 0.10}, Fallback: true},
	{ID: "claude-haiku-5-5", Name: "Claude Haiku 5.5", Note: "cheapest, shallower review", Price: price{In: 0.10, Out: 0.50, CacheRead: 0.01, LongIn: 0.50, LongOut: 2.50}},
}

// Models a declined request can fall back to (server side). Used only for
// the cost estimate.
var fallbackPrices = map[string]price{
	"claude-opus-5":   {In: 5, Out: 25, CacheRead: 0.50},
	"claude-opus-4-8": {In: 5, Out: 25, CacheRead: 0.50},
	"claude-sonnet-5": {In: 2, Out: 10, CacheRead: 0.20},
}

var efforts = []struct{ ID, Note string }{
	{"low", "fastest, fewest tool calls"},
	{"medium", ""},
	{"high", "recommended"},
	{"xhigh", ""},
	{"max", "most thorough, most expensive"},
}

func modelByID(id string) (modelInfo, bool) {
	for _, m := range models {
		if m.ID == id {
			return m, true
		}
	}
	return modelInfo{}, false
}

func priceFor(model string) price {
	if m, ok := modelByID(model); ok {
		return m.Price
	}
	if p, ok := fallbackPrices[model]; ok {
		return p
	}
	return price{In: 8, Out: 40, CacheRead: 0.80} // unknown: assume the expensive end
}

// cost estimates one request. Cache writes (5 minute TTL) cost 1.25 times the
// input price.
func (p price) cost(in, out, cacheRead, cacheWrite int64) float64 {
	pin, pout := p.In, p.Out
	if p.LongIn > 0 && in+cacheRead+cacheWrite > 100_000 {
		pin, pout = p.LongIn, p.LongOut
	}
	return (float64(in)*pin + float64(out)*pout + float64(cacheRead)*p.CacheRead + float64(cacheWrite)*pin*1.25) / 1e6
}

var timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

func (s Settings) validate() error {
	if !timeRe.MatchString(s.ScheduleTime) {
		return fmt.Errorf("time must look like 20:00")
	}
	if _, ok := modelByID(s.Model); !ok {
		return fmt.Errorf("unknown model %q", s.Model)
	}
	ok := false
	for _, e := range efforts {
		ok = ok || e.ID == s.Effort
	}
	if !ok {
		return fmt.Errorf("unknown effort %q", s.Effort)
	}
	if s.MaxCostUSD < 0.05 || s.MaxCostUSD > 100 {
		return fmt.Errorf("maximum cost per run must be between 0.05 and 100 USD")
	}
	if s.MaxTurns < 3 || s.MaxTurns > 300 {
		return fmt.Errorf("maximum requests per run must be between 3 and 300")
	}
	if s.DigestKB < 20 || s.DigestKB > 2000 {
		return fmt.Errorf("digest size must be between 20 and 2000 KB")
	}
	return nil
}
