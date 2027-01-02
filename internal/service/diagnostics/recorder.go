package diagnostics

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// keptLines is how many warnings and errors are remembered, maxLine how much of each.
const (
	keptLines = 300
	maxLine   = 500
)

// Recorder passes the log on and remembers its latest warnings and errors in memory: a report is asked for where nobody
// can get at the container's output.
type Recorder struct {
	next slog.Handler
	// attrs are those of the logger this one was derived from, as they are written.
	attrs  string
	prefix string
	kept   *lines
}

type line struct {
	at time.Time
	// text is the message, a constant of the program; details are its values, which may have come from outside.
	text, details string
}

type lines struct {
	mu    sync.Mutex
	items []line
	next  int
	total int
}

// NewRecorder returns a handler that writes through next.
func NewRecorder(next slog.Handler) *Recorder {
	return &Recorder{next: next, kept: &lines{items: make([]line, 0, keptLines)}}
}

func (r *Recorder) Enabled(ctx context.Context, level slog.Level) bool {
	return r.next.Enabled(ctx, level)
}

func (r *Recorder) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		var details strings.Builder
		details.WriteString(r.attrs)
		record.Attrs(func(attr slog.Attr) bool {
			writeAttr(&details, r.prefix, attr)
			return true
		})
		r.kept.add(line{at: record.Time.UTC(), text: record.Message, details: strings.TrimSpace(details.String())})
	}
	return r.next.Handle(ctx, record)
}

func (r *Recorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	var out strings.Builder
	out.WriteString(r.attrs)
	for _, attr := range attrs {
		writeAttr(&out, r.prefix, attr)
	}
	return &Recorder{next: r.next.WithAttrs(attrs), attrs: out.String(), prefix: r.prefix, kept: r.kept}
}

func (r *Recorder) WithGroup(name string) slog.Handler {
	if name == "" {
		return r
	}
	return &Recorder{next: r.next.WithGroup(name), attrs: r.attrs, prefix: r.prefix + name + ".", kept: r.kept}
}

// writeAttr adds " key=value". A stack says where in the program, in a hundred lines: it stays in the container's log.
func writeAttr(out *strings.Builder, prefix string, attr slog.Attr) {
	value := attr.Value.Resolve()
	if attr.Key == "stack" || attr.Equal(slog.Attr{}) {
		return
	}
	if value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			prefix += attr.Key + "."
		}
		for _, member := range value.Group() {
			writeAttr(out, prefix, member)
		}
		return
	}
	if out.Len() > 4*maxLine {
		return
	}
	out.WriteString(" " + prefix + attr.Key + "=" + value.String())
}

func (l *lines) add(item line) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total++
	if len(l.items) < keptLines {
		l.items = append(l.items, item)
		return
	}
	l.items[l.next] = item
	l.next = (l.next + 1) % keptLines
}

// snapshot is what is remembered, the oldest first, and how many there were in all.
func (l *lines) snapshot() ([]line, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append(append([]line(nil), l.items[l.next:]...), l.items[:l.next]...), l.total
}
