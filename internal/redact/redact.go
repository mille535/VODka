// Package redact removes credentials from text before it is logged,
// stored or returned by the API. Xtream credentials appear inside URLs
// and Go's HTTP errors include the URL, so every log line, stored error
// and API error must pass through a Redactor.
package redact

import (
	"context"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// Mask replaces every secret found in text.
const Mask = "[redacted]"

// Redactor replaces known secrets with Mask. Secrets are matched in both
// their raw form and their URL-escaped forms.
type Redactor struct {
	mu   sync.RWMutex
	reps []string // secrets and escaped forms, longest first
}

// New returns an empty Redactor.
func New() *Redactor { return &Redactor{} }

// AddSecret registers a secret (for example a password or a username)
// together with its URL-escaped forms.
func (r *Redactor) AddSecret(secret string) {
	if secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.add(secret)
	if esc := url.QueryEscape(secret); esc != secret {
		r.add(esc)
	}
	if esc := url.PathEscape(secret); esc != secret {
		r.add(esc)
	}
	sort.Slice(r.reps, func(i, j int) bool { return len(r.reps[i]) > len(r.reps[j]) })
}

func (r *Redactor) add(s string) {
	for _, existing := range r.reps {
		if existing == s {
			return
		}
	}
	r.reps = append(r.reps, s)
}

// Replace returns s with every known secret replaced by Mask.
func (r *Redactor) Replace(s string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rep := range r.reps {
		s = strings.ReplaceAll(s, rep, Mask)
	}
	return s
}

// Handler returns an slog.Handler that redacts the message and every
// attribute value that has a text form: strings, errors and other
// non-string values (logged with fmt formatting). Attributes added
// with slog's With are redacted when they are registered, because the
// base handler appends them after this handler has seen the record
// (code review item 18).
func (r *Redactor) Handler(base slog.Handler) slog.Handler {
	return &handler{base: base, r: r}
}

type handler struct {
	base slog.Handler
	r    *Redactor
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool { return h.base.Enabled(ctx, l) }

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, h.redactAttr(a))
	}
	return &handler{base: h.base.WithAttrs(out), r: h.r}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{base: h.base.WithGroup(name), r: h.r}
}

func (h *handler) Handle(ctx context.Context, rec slog.Record) error {
	fixed := slog.NewRecord(rec.Time, rec.Level, h.r.Replace(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		fixed.AddAttrs(h.redactAttr(a))
		return true
	})
	return h.base.Handle(ctx, fixed)
}

func (h *handler) redactAttr(a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString, slog.KindAny:
		// Errors and arbitrary values are logged through their text
		// form; log.Error("x", "error", err) must not leak the
		// password carried by err.
		return slog.String(a.Key, h.r.Replace(a.Value.String()))
	case slog.KindGroup:
		args := make([]any, 0, len(a.Value.Group()))
		for _, sub := range a.Value.Group() {
			args = append(args, h.redactAttr(sub))
		}
		return slog.Group(a.Key, args...)
	default:
		return a
	}
}
