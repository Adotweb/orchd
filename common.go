package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func nowMs() int64 { return time.Now().UnixMilli() }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// tokenEqual compares in constant time and refuses unset/placeholder secrets.
func tokenEqual(given, expected string) bool {
	if expected == "" || strings.HasPrefix(expected, "CHANGE_ME") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(given), []byte(expected)) == 1
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// parseDur accepts Go durations ("15m", "90s") or plain milliseconds.
func parseDur(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(n) * time.Millisecond
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

// ---------- event log ----------

// Logger writes JSON events to stdout, a size-rotated file, an in-memory
// ring (for the API) and live subscribers (for the UI's event stream).
type Logger struct {
	mu   sync.Mutex
	ring [][]byte
	max  int
	path string
	file *os.File
	size int64
	subs map[chan []byte]struct{}
}

func NewLogger(path string, max int) *Logger {
	l := &Logger{max: max, path: path, subs: map[chan []byte]struct{}{}}
	if path != "" {
		l.restore()
		l.open()
	}
	return l
}

func (l *Logger) open() {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "log file:", err)
		return
	}
	l.file = f
	if st, err := f.Stat(); err == nil {
		l.size = st.Size()
	}
}

func (l *Logger) restore() {
	data, err := os.ReadFile(l.path)
	if err != nil {
		return
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) > l.max {
		lines = lines[len(lines)-l.max:]
	}
	for _, ln := range lines {
		if json.Valid(ln) {
			l.ring = append(l.ring, append([]byte(nil), ln...))
		}
	}
}

func (l *Logger) Log(level, event string, kv ...any) {
	rec := map[string]any{"level": level, "event": event}
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		v := kv[i+1]
		if e, ok := v.(error); ok {
			v = e.Error()
		}
		if s, ok := v.(string); ok && s == "" {
			continue
		}
		rec[k] = v
	}
	l.Write(rec)
}

func (l *Logger) Write(rec map[string]any) {
	if _, ok := rec["time"]; !ok {
		rec["time"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Println(string(b))
	l.ring = append(l.ring, b)
	if len(l.ring) > l.max {
		l.ring = append([][]byte(nil), l.ring[len(l.ring)-l.max:]...)
	}
	if l.file != nil {
		n, _ := l.file.Write(append(b, '\n'))
		l.size += int64(n)
		if l.size > 10<<20 {
			l.file.Close()
			_ = os.Rename(l.path, l.path+".1")
			l.size = 0
			l.open()
		}
	}
	for ch := range l.subs {
		select {
		case ch <- b:
		default: // slow subscriber: drop rather than block
		}
	}
}

func (l *Logger) Recent(n int) []json.RawMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > len(l.ring) {
		n = len(l.ring)
	}
	out := make([]json.RawMessage, 0, n)
	for _, b := range l.ring[len(l.ring)-n:] {
		out = append(out, b)
	}
	return out
}

func (l *Logger) Subscribe() (chan []byte, func()) {
	ch := make(chan []byte, 256)
	l.mu.Lock()
	l.subs[ch] = struct{}{}
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, ch)
		l.mu.Unlock()
	}
}

// ---------- http helpers ----------

type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func errf(status int, format string, a ...any) error {
	return &apiError{status, fmt.Sprintf(format, a...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		writeJSON(w, ae.status, map[string]string{"error": ae.msg})
		return
	}
	writeJSON(w, 500, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return errf(400, "read body: %v", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return errf(400, "Invalid JSON: %v", err)
	}
	return nil
}
