package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/surgepointprod/srt-relay/internal/control"
)

const (
	// DefaultLogCapacity is the default ring buffer size for srt-edge logs.
	DefaultLogCapacity = 500
	// DefaultLogLimit is the default GET /api/logs limit.
	DefaultLogLimit = 100
)

// LogBuffer is a thread-safe in-memory ring buffer of structured log entries.
type LogBuffer struct {
	mu      sync.RWMutex
	cap     int
	seq     uint64
	entries []control.LogEntry
}

// NewLogBuffer creates a ring buffer holding up to capacity entries.
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = DefaultLogCapacity
	}
	return &LogBuffer{
		cap:     capacity,
		entries: make([]control.LogEntry, 0, capacity),
	}
}

// Append records a new log entry and returns it.
func (b *LogBuffer) Append(level, channel, msg string) control.LogEntry {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return control.LogEntry{}
	}
	switch level {
	case "info", "warn", "error":
	default:
		level = "info"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	e := control.LogEntry{
		Seq:     b.seq,
		TS:      time.Now().UTC().Format(time.RFC3339),
		Level:   level,
		Channel: channel,
		Msg:     msg,
	}
	if len(b.entries) >= b.cap {
		copy(b.entries, b.entries[1:])
		b.entries[len(b.entries)-1] = e
	} else {
		b.entries = append(b.entries, e)
	}
	return e
}

// LatestSeq returns the highest sequence number recorded so far.
func (b *LogBuffer) LatestSeq() uint64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.seq
}

// Query returns entries matching sinceSeq and optional channel filter, capped by limit.
// When sinceSeq == 0, the most recent limit matching entries are returned in chronological order.
// When sinceSeq > 0, up to limit matching entries with seq > sinceSeq are returned in chronological order.
func (b *LogBuffer) Query(limit int, sinceSeq uint64, channel string) ([]control.LogEntry, uint64) {
	if limit <= 0 {
		limit = DefaultLogLimit
	}
	if limit > b.cap {
		limit = b.cap
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	latest := b.seq
	matched := make([]control.LogEntry, 0, min(limit, len(b.entries)))
	for _, e := range b.entries {
		if e.Seq <= sinceSeq {
			continue
		}
		if channel != "" && e.Channel != channel {
			continue
		}
		matched = append(matched, e)
	}
	if len(matched) > limit {
		if sinceSeq == 0 {
			matched = matched[len(matched)-limit:]
		} else {
			matched = matched[:limit]
		}
	}
	out := make([]control.LogEntry, len(matched))
	copy(out, matched)
	return out, latest
}

// logSinkWriter mirrors Go's standard log output to both an underlying writer (stderr)
// and a LogBuffer, parsing optional [ch:<id>] prefixes and inferring log levels.
type logSinkWriter struct {
	mu  sync.Mutex
	out io.Writer
	buf *LogBuffer
	rem []byte
}

func (w *logSinkWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.out != nil {
		_, _ = w.out.Write(p)
	}
	w.rem = append(w.rem, p...)
	for {
		i := bytes.IndexByte(w.rem, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(w.rem[:i]), "\r")
		w.rem = w.rem[i+1:]
		w.recordLine(line)
	}
	return len(p), nil
}

func (w *logSinkWriter) recordLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	// Strip standard log timestamp "2006/01/02 15:04:05 " if present.
	if len(line) >= 20 && line[4] == '/' && line[7] == '/' && line[10] == ' ' && line[13] == ':' && line[16] == ':' && line[19] == ' ' {
		line = line[20:]
	}
	channel := ""
	if strings.HasPrefix(line, "[ch:") {
		if end := strings.IndexByte(line, ']'); end > 4 {
			channel = line[4:end]
			line = strings.TrimSpace(line[end+1:])
		}
	}
	level := inferLogLevel(line)
	w.buf.Append(level, channel, line)
}

func inferLogLevel(msg string) string {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "error:") || strings.Contains(low, "failed") ||
		strings.Contains(low, "connection lost") || strings.Contains(low, "rejected") ||
		strings.Contains(low, "cannot ") || strings.Contains(low, "worker stopped:"):
		return "error"
	case strings.Contains(low, "warn") || strings.Contains(low, "not connecting") ||
		strings.Contains(low, "did not stop") || strings.Contains(low, "disabled"):
		return "warn"
	default:
		return "info"
	}
}

// attachStdLog hooks Go's standard log package into buf while still printing to stderr.
func attachStdLog(buf *LogBuffer) {
	log.SetOutput(&logSinkWriter{out: os.Stderr, buf: buf})
}

// emitLog writes a structured log entry directly to buf and prints it to stderr without double-logging.
func emitLog(buf *LogBuffer, level, channel, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if buf != nil {
		buf.Append(level, channel, msg)
	}
	prefix := ""
	if channel != "" {
		prefix = "[ch:" + channel + "] "
	}
	_, _ = fmt.Fprintf(os.Stderr, "%s %s%s\n", time.Now().Format("2006/01/02 15:04:05"), prefix, msg)
}
