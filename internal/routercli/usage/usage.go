// Package usage aggregates router telemetry (SQLite telemetry.db or legacy
// accounting JSONL) into per-day, per-model, and per-provider rollups for
// `router usage`.
//
// Load auto-detects SQLite vs JSONL so `router usage` works seamlessly against
// both the unified SQLite telemetry store and any legacy JSONL files.
package usage

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Entry is one completed generation loaded from SQLite or legacy JSONL.
type Entry struct {
	TS           float64 `json:"ts"`
	Model        string  `json:"model"`
	Provider     string  `json:"provider"`
	Ingress      string  `json:"ingress"`
	Upstream     string  `json:"upstream"`
	Status       int     `json:"status"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	DurationMS   int64   `json:"duration_ms"`
	Stream       bool    `json:"stream"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

// Rollup is the counted aggregate over a set of entries.
type Rollup struct {
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

func (r *Rollup) add(e Entry) {
	r.Requests++
	if e.Status >= 400 {
		r.Errors++
	}
	r.InputTokens += e.InputTokens
	r.OutputTokens += e.OutputTokens
	r.CachedTokens += e.CachedTokens
	r.CostUSD += e.CostUSD
}

// DayRollup aggregates one UTC calendar day (YYYY-MM-DD).
type DayRollup struct {
	Day string `json:"day"`
	Rollup
}

// ModelRollup aggregates one public model name.
type ModelRollup struct {
	Model string `json:"model"`
	Rollup
}

// ProviderRollup aggregates one provider name.
type ProviderRollup struct {
	Provider string `json:"provider"`
	Rollup
}

// Summary carries day, model, and provider groupings plus the window total.
type Summary struct {
	Days      []DayRollup      `json:"days"`
	Models    []ModelRollup    `json:"models"`
	Providers []ProviderRollup `json:"providers,omitempty"`
	Total     Rollup           `json:"total"`
}

var sqliteMagic = []byte("SQLite format 3\x00")

// Load parses a telemetry SQLite database or legacy JSONL file.
func Load(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read usage log: %w", err)
	}
	var hdr [16]byte
	n, _ := f.Read(hdr[:])
	_ = f.Close()

	if n == len(sqliteMagic) && bytes.Equal(hdr[:], sqliteMagic) {
		return loadSQLite(path)
	}
	return loadJSONL(path)
}

func loadSQLite(path string) ([]Entry, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open telemetry db: %w", err)
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT ts, model, provider, ingress, upstream, status,
		       input_tokens, output_tokens + reasoning_tokens, cache_read_tokens,
		       duration_ms, stream, cost_usd
		FROM requests ORDER BY ts ASC`)
	if err != nil {
		return nil, fmt.Errorf("query telemetry db: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var tsMS int64
		var stream int
		if err := rows.Scan(
			&tsMS, &e.Model, &e.Provider, &e.Ingress, &e.Upstream, &e.Status,
			&e.InputTokens, &e.OutputTokens, &e.CachedTokens,
			&e.DurationMS, &stream, &e.CostUSD,
		); err != nil {
			return nil, fmt.Errorf("scan telemetry row: %w", err)
		}
		e.TS = float64(tsMS) / 1000.0
		e.Stream = stream != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

func loadJSONL(path string) ([]Entry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read usage log: %w", err)
	}
	var out []Entry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e Entry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// Aggregate rolls entries up per UTC day, per model, and per provider.
func Aggregate(entries []Entry, now time.Time, days int) Summary {
	var s Summary
	dayIdx := map[string]int{}
	modelIdx := map[string]int{}
	provIdx := map[string]int{}
	cutoff := ""
	if days > 0 {
		cutoff = now.UTC().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	}
	for _, e := range entries {
		day := dayOf(e.TS)
		if cutoff != "" && day < cutoff {
			continue
		}
		s.Total.add(e)
		if i, ok := dayIdx[day]; ok {
			s.Days[i].add(e)
		} else {
			dayIdx[day] = len(s.Days)
			d := DayRollup{Day: day}
			d.add(e)
			s.Days = append(s.Days, d)
		}
		if e.Model != "" {
			if i, ok := modelIdx[e.Model]; ok {
				s.Models[i].add(e)
			} else {
				modelIdx[e.Model] = len(s.Models)
				m := ModelRollup{Model: e.Model}
				m.add(e)
				s.Models = append(s.Models, m)
			}
		}
		if e.Provider != "" {
			if i, ok := provIdx[e.Provider]; ok {
				s.Providers[i].add(e)
			} else {
				provIdx[e.Provider] = len(s.Providers)
				p := ProviderRollup{Provider: e.Provider}
				p.add(e)
				s.Providers = append(s.Providers, p)
			}
		}
	}
	sort.Slice(s.Days, func(i, j int) bool { return s.Days[i].Day < s.Days[j].Day })
	sort.Slice(s.Models, func(i, j int) bool { return s.Models[i].Model < s.Models[j].Model })
	sort.Slice(s.Providers, func(i, j int) bool { return s.Providers[i].Provider < s.Providers[j].Provider })
	return s
}

func dayOf(ts float64) string {
	return time.Unix(int64(ts), 0).UTC().Format("2006-01-02")
}

// RenderTable renders the summary as a human table. by selects "day", "model", or "provider".
func RenderTable(s Summary, by string) string {
	var b strings.Builder
	head := func(first string) {
		b.WriteString(first + "\tREQS\tERRS\tINPUT\tOUTPUT\tCACHED\n")
	}
	row := func(first string, r Rollup) {
		b.WriteString(first + "\t" +
			strconv.FormatInt(r.Requests, 10) + "\t" +
			strconv.FormatInt(r.Errors, 10) + "\t" +
			Humanize(r.InputTokens) + "\t" +
			Humanize(r.OutputTokens) + "\t" +
			Humanize(r.CachedTokens) + "\n")
	}
	switch by {
	case "model":
		head("MODEL")
		for _, m := range s.Models {
			row(m.Model, m.Rollup)
		}
	case "provider":
		head("PROVIDER")
		for _, p := range s.Providers {
			row(p.Provider, p.Rollup)
		}
	default:
		head("DAY")
		for _, d := range s.Days {
			row(d.Day, d.Rollup)
		}
	}
	row("TOTAL", s.Total)
	return alignColumns(b.String())
}

func alignColumns(table string) string {
	lines := strings.Split(strings.TrimSuffix(table, "\n"), "\n")
	widths := make([]int, 6)
	for _, line := range lines {
		for i, cell := range strings.Split(line, "\t") {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}
	var b strings.Builder
	for _, line := range lines {
		cells := strings.Split(line, "\t")
		for i, cell := range cells {
			if i > 0 {
				b.WriteString("  ")
			}
			pad := widths[i] - len(cell)
			if i == 0 {
				b.WriteString(cell + strings.Repeat(" ", pad))
			} else {
				b.WriteString(strings.Repeat(" ", pad) + cell)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// RenderJSON renders the typed --json output with two-space indentation.
func RenderJSON(s Summary) string {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

// Humanize renders a token count in 1.2M style.
func Humanize(n int64) string {
	switch {
	case n < 0:
		return "0"
	case n < 1000:
		return strconv.FormatInt(n, 10)
	case n < 1000*1000:
		return scaled(n, 1000, "K")
	case n < 1000*1000*1000:
		return scaled(n, 1000*1000, "M")
	default:
		return scaled(n, 1000*1000*1000, "B")
	}
}

func scaled(n int64, unit int64, suffix string) string {
	v := float64(n) / float64(unit)
	s := strconv.FormatFloat(v, 'f', 1, 64)
	s = strings.TrimSuffix(s, ".0")
	return s + suffix
}
