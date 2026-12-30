package xtream

// Xtream panels return inconsistent JSON (spec section 4.1): numbers
// sent as strings and strings sent as numbers, null/""/missing for any
// optional field, and [] where an object is expected. The flex* types
// below decode those variations into one canonical shape. A value that
// cannot make sense (a string where a number is expected, an object
// where a string is expected) is treated as missing, never as an error,
// so one odd field does not discard a whole entry.

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// flexString accepts a JSON string or number. null, "", missing keys and
// other JSON types leave it empty with Present false.
type flexString struct {
	V       string
	Present bool
}

func (f *flexString) UnmarshalJSON(b []byte) error {
	*f = flexString{}
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	if len(s) >= 2 && s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err == nil {
			*f = flexString{V: str, Present: true}
		}
		return nil
	}
	// A number where a string is expected.
	var num json.Number
	if err := json.Unmarshal(b, &num); err == nil {
		*f = flexString{V: num.String(), Present: true}
	}
	return nil
}

// flexInt accepts a JSON number or a string containing a number
// (including "3.0"). Anything else is treated as missing.
type flexInt struct {
	V       int
	Present bool
}

func (f *flexInt) UnmarshalJSON(b []byte) error {
	*f = flexInt{}
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	raw := s
	if len(s) >= 2 && s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return nil
		}
		raw = strings.TrimSpace(str)
	}
	if raw == "" {
		return nil
	}
	if n, err := strconv.Atoi(raw); err == nil {
		*f = flexInt{V: n, Present: true}
		return nil
	}
	if fl, err := strconv.ParseFloat(raw, 64); err == nil {
		*f = flexInt{V: int(fl), Present: true}
	}
	return nil
}

// flexFloat accepts a JSON number or a numeric string, including "8.5".
type flexFloat struct {
	V       float64
	Present bool
}

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	*f = flexFloat{}
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	raw := s
	if len(s) >= 2 && s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return nil
		}
		raw = strings.TrimSpace(str)
	}
	if raw == "" {
		return nil
	}
	if fl, err := strconv.ParseFloat(raw, 64); err == nil {
		*f = flexFloat{V: fl, Present: true}
	}
	return nil
}

// flexTime accepts Unix seconds (as a number or a string) or a date in
// "YYYY-MM-DD" form. The result is UTC. Anything else is treated as
// missing (zero time, Present false).
type flexTime struct {
	V       time.Time
	Present bool
}

func (f *flexTime) UnmarshalJSON(b []byte) error {
	*f = flexTime{}
	s := strings.TrimSpace(string(b))
	if s == "null" {
		return nil
	}
	raw := s
	if len(s) >= 2 && s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return nil
		}
		raw = strings.TrimSpace(str)
	}
	if raw == "" {
		return nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		*f = flexTime{V: time.Unix(n, 0).UTC(), Present: true}
		return nil
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			*f = flexTime{V: t.UTC(), Present: true}
			return nil
		}
	}
	return nil
}

// unix returns the value as Unix seconds, or 0 when missing.
func (f flexTime) unix() int64 {
	if !f.Present {
		return 0
	}
	return f.V.Unix()
}
