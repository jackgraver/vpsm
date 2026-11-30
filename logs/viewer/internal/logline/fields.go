package logline

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Field is one key of a JSON log line, in the order the line gave it.
type Field struct {
	Key string
	// Value is the value as text: strings unquoted, nested objects and
	// arrays as compact JSON.
	Value string
	// Nested is set when the value was an object or array, for Detail.
	Nested json.RawMessage
}

// Keys that say what a line is about. They are shown first, in this order,
// so a row cut at the terminal's width still has the route and the status.
var leadKeys = []string{
	"event", "method", "route", "path", "status", "latency_ms", "duration_ms", "duration",
	"username", "user", "err", "error",
}

// Keys a summary leaves out because the row already shows them: the level
// (badge) and the time (prefix). "msg" leads the summary instead.
var (
	dropKeys = map[string]bool{
		"time": true, "ts": true, "timestamp": true, "@timestamp": true,
		"level": true, "lvl": true, "severity": true,
	}
	msgKeys = []string{"msg", "message"}
)

// jsonFields splits a JSON object into its fields in source order. ok is
// false for anything that is not a non-empty object.
func jsonFields(s string) (fields []Field, ok bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, isStr := kt.(string)
		var raw json.RawMessage
		if !isStr || dec.Decode(&raw) != nil {
			return nil, false
		}
		fields = append(fields, fieldFrom(key, raw))
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	return fields, len(fields) > 0
}

func fieldFrom(key string, raw json.RawMessage) Field {
	f := Field{Key: key}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) == nil {
			f.Value = s
			return f
		}
	case '{', '[':
		var buf bytes.Buffer
		if json.Compact(&buf, raw) == nil {
			f.Value, f.Nested = buf.String(), raw
			return f
		}
	}
	f.Value = string(raw)
	return f
}

// Fields parses text as a JSON log line and returns its fields, leading
// keys first. A prefix before the first '{' (the timestamp the viewer adds
// to pulled lines) is returned apart. ok is false if text is not a JSON
// object.
func Fields(text string) (prefix string, fields []Field, ok bool) {
	start := strings.IndexByte(text, '{')
	if start < 0 {
		return "", nil, false
	}
	fields, ok = jsonFields(strings.TrimSpace(text[start:]))
	if !ok {
		return "", nil, false
	}
	return strings.TrimSpace(text[:start]), orderFields(fields), true
}

func orderFields(fields []Field) []Field {
	out := make([]Field, 0, len(fields))
	used := make([]bool, len(fields))
	for _, k := range leadKeys {
		for i, f := range fields {
			if !used[i] && f.Key == k {
				out = append(out, f)
				used[i] = true
			}
		}
	}
	for i, f := range fields {
		if !used[i] {
			out = append(out, f)
		}
	}
	return out
}

// summarize turns a JSON object line into "msg key=value key=value ...",
// with nothing dropped but the keys the row shows elsewhere (level, time).
// ok is false when text is not a JSON object.
func summarize(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return "", false
	}
	fields, ok := jsonFields(trimmed)
	if !ok {
		return "", false
	}
	var msg string
	var rest []Field
	for _, f := range fields {
		switch {
		case msg == "" && isMsgKey(f.Key) && f.Nested == nil:
			msg = f.Value
		case dropKeys[f.Key] && f.Nested == nil:
		default:
			rest = append(rest, f)
		}
	}
	var b strings.Builder
	b.WriteString(strings.ReplaceAll(msg, "\n", " ↵ "))
	for _, f := range orderFields(rest) {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(f.Key)
		b.WriteByte('=')
		b.WriteString(quoteValue(f.Value, f.Nested != nil))
	}
	return b.String(), true
}

func isMsgKey(k string) bool {
	for _, m := range msgKeys {
		if k == m {
			return true
		}
	}
	return false
}

// quoteValue quotes a value only when leaving it bare would be ambiguous.
func quoteValue(v string, nested bool) string {
	if nested {
		return v
	}
	if v == "" || strings.ContainsAny(v, " \t\n\"=") {
		return strconv.Quote(v)
	}
	return v
}

// Display is the line as the viewer's list shows it: a JSON line becomes
// its timestamp and "msg key=value ..." summary, anything else is the text.
func (e Entry) Display() string {
	if e.Summary == "" {
		return e.Text
	}
	if e.Time.IsZero() {
		return e.Summary
	}
	return stamp(e.Time) + " " + e.Summary
}

// Printable is Display with the level added after the time, for -print:
// one self-describing line that an agent or a grep can read without the
// viewer's colour. Lines that are not JSON are printed as they are.
func (e Entry) Printable() string {
	if e.Summary == "" {
		return e.Text
	}
	var parts []string
	if !e.Time.IsZero() {
		parts = append(parts, stamp(e.Time))
	}
	if l := e.Level.String(); l != "" {
		parts = append(parts, l)
	}
	parts = append(parts, e.Summary)
	return strings.Join(parts, " ")
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// Inline renders one JSON value on a line: an object as key=value pairs,
// anything else as it reads.
func Inline(raw json.RawMessage) string {
	if len(raw) > 0 && raw[0] == '{' {
		if fields, ok := jsonFields(string(raw)); ok {
			parts := make([]string, len(fields))
			for i, f := range fields {
				parts[i] = f.Key + "=" + quoteValue(f.Value, f.Nested != nil)
			}
			return strings.Join(parts, " ")
		}
	}
	return fieldFrom("", raw).Value
}
