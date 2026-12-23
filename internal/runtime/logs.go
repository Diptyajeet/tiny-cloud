package runtime

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultLogSize = 10 << 20
	logBackups     = 2
	maxLogLine     = 64 << 10
	redacted       = "[REDACTED]"
)

// logWriter stores container output as "<time> <stream> <text>" lines and
// rotates path -> path.1 -> path.2.
type logWriter struct {
	mu     sync.Mutex
	path   string
	max    int64
	f      *os.File
	size   int64
	secret *strings.Replacer
}

func newLogWriter(path string, max int64, secretEnv []string) (*logWriter, error) {
	if max <= 0 {
		max = defaultLogSize
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &logWriter{path: path, max: max, f: f, size: st.Size(), secret: Redactor(secretEnv)}, nil
}

// Redactor hides secret values an application prints. Values shorter than four
// bytes are left alone: replacing them would mangle unrelated text.
func Redactor(env []string) *strings.Replacer {
	var values []string
	for _, e := range env {
		_, v, _ := strings.Cut(e, "=")
		for _, line := range strings.Split(v, "\n") {
			if len(strings.TrimSpace(line)) >= 4 {
				values = append(values, line)
			}
		}
	}
	// At one position the replacer takes the first match. With the longest
	// first, a secret that starts with another one is hidden completely.
	slices.SortFunc(values, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	var pairs []string
	for _, v := range values {
		pairs = append(pairs, v, redacted)
	}
	return strings.NewReplacer(pairs...)
}

func (w *logWriter) line(stream string, text []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := fmt.Sprintf("%s %s %s\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), stream,
		w.secret.Replace(strings.ToValidUTF8(string(text), "\uFFFD")))
	if w.size > 0 && w.size+int64(len(s)) > w.max {
		if err := w.rotate(); err != nil {
			return err
		}
	}
	n, err := io.WriteString(w.f, s)
	w.size += int64(n)
	return err
}

func (w *logWriter) rotate() error {
	if err := w.f.Close(); err != nil {
		return err
	}
	for i := logBackups - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", w.path, i), fmt.Sprintf("%s.%d", w.path, i+1))
	}
	if err := os.Rename(w.path, w.path+".1"); err != nil {
		return err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w.f, w.size = f, 0
	return nil
}

// copy reads r until EOF. It keeps draining even if the disk is full, so that
// a full disk cannot block the application on a write to stdout.
func (w *logWriter) copy(stream string, r io.Reader) {
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		b, err := br.ReadSlice('\n')
		if len(b) > 0 {
			_ = w.line(stream, bytes.TrimRight(b, "\r\n"))
		}
		if err != nil && err != bufio.ErrBufferFull {
			return
		}
	}
}

func (w *logWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}

// TailLogs writes the last n lines (all if n < 0) and, when follow is set,
// keeps going until done reports true or ctx ends.
func TailLogs(ctx context.Context, path string, n int, follow bool, done func() bool, out io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { f.Close() }()
	var old []byte
	for i := logBackups; i >= 1; i-- {
		if b, err := os.ReadFile(fmt.Sprintf("%s.%d", path, i)); err == nil {
			old = append(old, b...)
		}
	}
	cur, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if _, err := out.Write(lastLines(append(old, cur...), n)); err != nil {
		return err
	}
	if !follow {
		return nil
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		finished := done()
		if _, err := io.Copy(out, f); err != nil {
			return err
		}
		if fl, ok := out.(interface{ Flush() }); ok {
			fl.Flush()
		}
		// After a rotation the open file is the backup; it has just been
		// drained, so move on to the new one.
		if a, err := f.Stat(); err == nil {
			if b, err := os.Stat(path); err == nil && !os.SameFile(a, b) {
				if nf, err := os.Open(path); err == nil {
					_, _ = io.Copy(out, f)
					f.Close()
					f = nf
					continue
				}
			}
		}
		if finished {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func lastLines(b []byte, n int) []byte {
	if n < 0 {
		return b
	}
	end := len(b)
	if end > 0 && b[end-1] == '\n' {
		end--
	}
	for i := end - 1; i >= 0; i-- {
		if b[i] == '\n' {
			if n--; n == 0 {
				return b[i+1:]
			}
		}
	}
	if n <= 0 {
		return nil
	}
	return b
}
