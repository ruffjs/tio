package monitor

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultInterval and DefaultHistory are the shared sampling defaults.
	DefaultInterval = 15 * time.Second
	DefaultHistory  = 24 * time.Hour

	// historyBatch is how many samples are buffered before one disk write
	// when the caller does not derive a batch size from its interval.
	historyBatch = 4
	// SeriesGap is the largest gap that still yields a rate between samples.
	SeriesGap = 90 * time.Second
)

// Options configures a sampler's interval, retention and history file.
type Options struct {
	Interval    time.Duration
	History     time.Duration
	HistoryFile string
}

// Store persists one monitor's samples as JSON lines. Writes are batched
// and flushed by the monitor; a write failure disables persistence for the
// process instead of failing the monitor.
type Store[T any] struct {
	path     string
	timeOf   func(T) time.Time
	retain   time.Duration
	batch    int
	disabled bool

	mu  sync.Mutex
	f   *os.File
	buf []T
}

func NewStore[T any](path string, timeOf func(T) time.Time, retain time.Duration, batch int) *Store[T] {
	h := &Store[T]{path: path, timeOf: timeOf, retain: retain, batch: batch}
	if path == "" {
		h.disabled = true
		return h
	}
	if batch < 1 {
		batch = historyBatch
	}
	h.batch = batch
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.disable("create directory", err)
		return h
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		h.disable("open", err)
		return h
	}
	h.f = f
	return h
}

func (h *Store[T]) disable(action string, err error) {
	h.disabled = true
	slog.Warn("monitor history disabled", "path", h.path, "action", action, "error", err)
}

// load returns the persisted samples newer than the retention window.
func (h *Store[T]) Load() []T {
	if h.disabled || h.path == "" {
		return nil
	}
	f, err := os.Open(h.path)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("monitor history load failed", "path", h.path, "error", err)
		}
		return nil
	}
	defer f.Close()

	cutoff := time.Now().Add(-h.retain)
	out := make([]T, 0, 32)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var v T
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			continue // partial tail from a crash
		}
		if h.timeOf(v).After(cutoff) {
			out = append(out, v)
		}
	}
	if err := sc.Err(); err != nil {
		slog.Warn("monitor history read failed", "path", h.path, "error", err)
	}
	return out
}

func (h *Store[T]) Append(v T) {
	h.mu.Lock()
	if h.disabled || h.f == nil {
		h.mu.Unlock()
		return
	}
	h.buf = append(h.buf, v)
	due := len(h.buf) >= h.batch
	h.mu.Unlock()
	if due {
		h.flush()
	}
}

func (h *Store[T]) flush() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.flushLocked()
}

func (h *Store[T]) flushLocked() {
	if h.disabled || h.f == nil || len(h.buf) == 0 {
		return
	}
	for _, v := range h.buf {
		b, err := json.Marshal(v)
		if err != nil {
			continue
		}
		if _, err := h.f.Write(append(b, '\n')); err != nil {
			h.disable("write", err)
			return
		}
	}
	h.buf = h.buf[:0]
}

// rewrite replaces the file with all, dropping samples older than the retention
// window. It runs hourly so the file stays bounded.
func (h *Store[T]) Rewrite(all []T) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.disabled || h.f == nil {
		return
	}
	cutoff := time.Now().Add(-h.retain)
	tmp := h.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		slog.Warn("monitor history rewrite failed", "path", h.path, "error", err)
		return
	}
	w := bufio.NewWriter(f)
	for _, v := range all {
		if !h.timeOf(v).After(cutoff) {
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			continue
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			f.Close()
			os.Remove(tmp)
			slog.Warn("monitor history rewrite failed", "path", h.path, "error", err)
			return
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		slog.Warn("monitor history rewrite failed", "path", h.path, "error", err)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		slog.Warn("monitor history rewrite failed", "path", h.path, "error", err)
		return
	}
	h.f.Close()
	h.f = nil
	if err := os.Rename(tmp, h.path); err != nil {
		h.disable("rewrite", err)
		return
	}
	nf, err := os.OpenFile(h.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		h.disable("reopen", err)
		return
	}
	h.f = nf
	h.buf = h.buf[:0]
}

func (h *Store[T]) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.disabled {
		return
	}
	h.flushLocked()
	if h.f != nil {
		if err := h.f.Close(); err != nil {
			slog.Warn("monitor history close failed", "path", h.path, "error", err)
		}
		h.f = nil
	}
	h.disabled = true
}

// seriesStep returns the display decimation for a range: 3h/6h keep 15s,
// 12h uses 30s and 24h uses 60s.
func Step(d time.Duration) int {
	switch {
	case d > 12*time.Hour:
		return 4
	case d > 6*time.Hour:
		return 2
	default:
		return 1
	}
}

// thinSamples takes every step-th sample, preserving the last sample.
func Thin[T any](s []T, step int) []T {
	if step <= 1 || len(s) <= 1 {
		return s
	}
	out := make([]T, 0, len(s)/step+1)
	for i := 0; i < len(s); i += step {
		out = append(out, s[i])
	}
	if (len(s)-1)%step != 0 {
		out = append(out, s[len(s)-1])
	}
	return out
}
