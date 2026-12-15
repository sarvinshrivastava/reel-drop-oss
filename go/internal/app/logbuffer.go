package app

// In-process log capture for the dashboard.
// logInfo/logWarn/logError replace console.log/warn/error: every line lands
// on stdout, in the in-memory ring (the dashboard live tail), and in a
// size-rotated file — formatted once and redacted first. Logging must never
// crash the service: all filesystem work is best-effort.

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

type LogLine struct {
	Seq   int64  `json:"seq"`
	Ts    int64  `json:"ts"`
	Level string `json:"level"`
	Text  string `json:"text"`
}

const ringMax = 1000
const logFileMaxBytes = 5 * 1024 * 1024

var (
	logMu   sync.Mutex
	ring    []LogLine
	logSeq  int64
	logFile string
)

func initLogging() {
	_ = os.MkdirAll(config.LOGS_DIR, 0o755) //nolint:gosec // G301: mode must stay readable by older retained Go images sharing the volume
	logFile = filepath.Join(config.LOGS_DIR, "reel-drop.log")
	// Log files written before redaction may hold tokens: delete them once.
	marker := filepath.Join(config.LOGS_DIR, ".redacted-v1")
	if _, err := os.Stat(marker); err != nil {
		_ = os.Remove(logFile)
		_ = os.Remove(logFile + ".1")
		_ = os.WriteFile(marker, []byte{}, 0o644) //nolint:gosec // G306: empty marker file, mode must stay readable by older retained Go images sharing the volume
	}
}

func rotateLogIfNeeded() {
	if st, err := os.Stat(logFile); err == nil && st.Size() > logFileMaxBytes {
		_ = os.Rename(logFile, logFile+".1")
	}
}

func logAppend(level, text string) string {
	text = redact(text)
	logMu.Lock()
	logSeq++
	line := LogLine{Seq: logSeq, Ts: nowMs(), Level: level, Text: text}
	ring = append(ring, line)
	if len(ring) > ringMax {
		ring = append([]LogLine(nil), ring[len(ring)-ringMax:]...)
	}
	// R18: the file line is `<toISOString> <level> <text>`,
	// appended and rotated under the same lock so lines never interleave.
	if logFile != "" {
		f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: path is LOGS_DIR/reel-drop.log from config, not request input
		if err == nil {
			_, _ = fmt.Fprintf(f, "%s %s %s\n", isoMs(line.Ts), level, text)
			_ = f.Close()
			rotateLogIfNeeded()
		}
	}
	logMu.Unlock()
	return text
}

// logInfo goes to stdout; logWarn/logError to stderr, like console.warn/error (R18).
func logInfo(format string, args ...any) {
	_, _ = fmt.Fprintln(os.Stdout, logAppend("info", fmt.Sprintf(format, args...)))
}
func logWarn(format string, args ...any) {
	_, _ = fmt.Fprintln(os.Stderr, logAppend("warn", fmt.Sprintf(format, args...)))
}
func logError(format string, args ...any) {
	_, _ = fmt.Fprintln(os.Stderr, logAppend("error", fmt.Sprintf(format, args...)))
}

// logsSince: lines with seq > cursor, newest last. Cursor 0 with an
// already-full ring returns the most recent `limit` lines.
func logsSince(cursor int64, limit int) (lines []LogLine, next int64) {
	if limit <= 0 {
		limit = 250
	}
	logMu.Lock()
	defer logMu.Unlock()
	for _, l := range ring {
		if l.Seq > cursor {
			lines = append(lines, l)
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	next = cursor
	if len(lines) > 0 {
		next = lines[len(lines)-1].Seq
	}
	return lines, next
}
