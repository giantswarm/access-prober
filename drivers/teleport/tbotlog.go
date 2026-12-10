package teleport

import (
	"encoding/json"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// tbotRecord is one tbot JSON log record.
type tbotRecord struct {
	level   slog.Level
	message string
	attrs   []slog.Attr
	// problem is the text describing a warning or an error for the exit
	// description, or "" for an info or debug record.
	problem string
}

// parseTbotJSON reads a line of tbot's JSON log format.
func parseTbotJSON(line string) (tbotRecord, bool) {
	if !strings.HasPrefix(strings.TrimSpace(line), "{") {
		return tbotRecord{}, false
	}
	var m map[string]any // a repeated key: the last one wins
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		return tbotRecord{}, false
	}
	msg, ok := m["message"].(string)
	if !ok {
		return tbotRecord{}, false
	}

	rec := tbotRecord{level: tbotLevel(m["level"]), message: msg}
	if c, ok := m["component"].(string); ok {
		rec.attrs = append(rec.attrs, slog.String("tbot_component", c))
	}
	if c, ok := m["caller"]; ok {
		rec.attrs = append(rec.attrs, slog.Any("caller", c))
	}
	var fields []any
	for _, k := range slices.Sorted(maps.Keys(m)) {
		switch k {
		case "timestamp", "level", "message", "component", "caller":
		default:
			fields = append(fields, slog.Any(k, m[k]))
		}
	}
	if len(fields) > 0 {
		rec.attrs = append(rec.attrs, slog.Group("fields", fields...))
	}

	if rec.level >= slog.LevelWarn {
		rec.problem = msg
		if e, ok := m["error"].(string); ok && e != "" {
			rec.problem += ": " + e
		}
	}
	return rec, true
}

func tbotLevel(v any) slog.Level {
	s, _ := v.(string)
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error", "fatal":
		return slog.LevelError
	}
	return slog.LevelInfo
}
