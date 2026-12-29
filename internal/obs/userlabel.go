package obs

import (
	"context"
	"log/slog"
	"sync/atomic"
)

const (
	// logKeyUserID is the attribute every log line uses for the internal user id.
	logKeyUserID = "user_id"
	// logKeyUser is the attribute added beside it: the human-readable label of that
	// user, so an operator reading logs of many users can tell who a line is about.
	logKeyUser = "user"
)

// LabelLookup returns the human-readable label of a user id, or false when none
// is known. It must answer from memory: slog calls it from any goroutine, even
// while a store transaction holds the database's single connection.
type LabelLookup func(userID string) (string, bool)

// UserLabeler adds a "user" attribute beside every "user_id" attribute of a log
// line. The logger is built before the store opens, so the lookup is set later;
// until then lines carry the id alone.
type UserLabeler struct {
	lookup atomic.Pointer[LabelLookup]
}

// NewUserLabeler returns a labeler with no lookup set.
func NewUserLabeler() *UserLabeler { return &UserLabeler{} }

// SetLookup sets the source of labels. A nil lookup removes it.
func (l *UserLabeler) SetLookup(f LabelLookup) {
	if f == nil {
		l.lookup.Store(nil)

		return
	}

	l.lookup.Store(&f)
}

// Wrap returns a handler that labels the records it passes to inner.
func (l *UserLabeler) Wrap(inner slog.Handler) slog.Handler {
	return &labelHandler{l: l, inner: inner}
}

// label returns the label of the user id found in attrs, or "" when the attrs
// hold no user id, already hold a "user" attribute, or no label is known.
func (l *UserLabeler) label(attrs []slog.Attr) string {
	fn := l.lookup.Load()
	if fn == nil {
		return ""
	}

	var id string

	for _, a := range attrs {
		switch a.Key {
		case logKeyUser:
			return ""
		case logKeyUserID:
			if v := a.Value.Resolve(); v.Kind() == slog.KindString {
				id = v.String()
			}
		}
	}

	if id == "" {
		return ""
	}

	label, ok := (*fn)(id)
	if !ok {
		return ""
	}

	return label
}

type labelHandler struct {
	l     *UserLabeler
	inner slog.Handler
}

func (h *labelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *labelHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a)

		return true
	})

	if label := h.l.label(attrs); label != "" {
		// Clone: a handler must not change the caller's record.
		r = r.Clone()
		r.AddAttrs(slog.String(logKeyUser, label))
	}

	return h.inner.Handle(ctx, r)
}

// WithAttrs labels a logger built with a user id (log.With), once, when it is built.
func (h *labelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if label := h.l.label(attrs); label != "" {
		attrs = append(append([]slog.Attr(nil), attrs...), slog.String(logKeyUser, label))
	}

	return &labelHandler{l: h.l, inner: h.inner.WithAttrs(attrs)}
}

func (h *labelHandler) WithGroup(name string) slog.Handler {
	return &labelHandler{l: h.l, inner: h.inner.WithGroup(name)}
}
