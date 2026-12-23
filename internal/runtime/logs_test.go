package runtime

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogRotationAndRedaction(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	w, err := newLogWriter(p, 400, []string{"TOKEN=hunter2hunter2", "X=ab"})
	if err != nil {
		t.Fatal(err)
	}
	var in strings.Builder
	for i := range 40 {
		fmt.Fprintf(&in, "line %d ab hunter2hunter2\n", i)
	}
	w.copy("out", strings.NewReader(in.String()))
	w.Close()
	for i := 0; i <= logBackups; i++ {
		name := p
		if i > 0 {
			name = fmt.Sprintf("%s.%d", p, i)
		}
		st, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > 400 {
			t.Errorf("%s is %d bytes, limit 400", name, st.Size())
		}
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Error("too many backups kept")
	}
	var out bytes.Buffer
	if err := TailLogs(context.Background(), p, 3, false, nil, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Error("secret reached the log")
	}
	if got := strings.Count(out.String(), "\n"); got != 3 {
		t.Errorf("tail 3 returned %d lines: %q", got, out.String())
	}
	if !strings.Contains(out.String(), "line 39 ab [REDACTED]") {
		t.Errorf("unexpected tail %q", out.String())
	}
}

func TestLastLines(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{{"a\nb\nc\n", 2, "b\nc\n"}, {"a\n", 5, "a\n"}, {"", 3, ""}, {"a\nb", 1, "b"}, {"a\nb\n", 0, ""}, {"a\nb\n", -1, "a\nb\n"}} {
		if got := string(lastLines([]byte(c.in), c.n)); got != c.want {
			t.Errorf("lastLines(%q,%d)=%q want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestSpecValidate(t *testing.T) {
	good := Spec{ID: "a", Args: []string{"x"}, Layers: []string{"/l"}, Memory: 64 << 20, CPU: 1, Pids: 10}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Spec){
		"traversal id":  func(s *Spec) { s.ID = "../x" },
		"overlay split": func(s *Spec) { s.Layers = []string{"/a:/etc"} },
		"mount root":    func(s *Spec) { s.Mounts = []Mount{{Target: "/"}} },
		"mount dotdot":  func(s *Spec) { s.Mounts = []Mount{{Target: "/a/../../b"}} },
		"bad env":       func(s *Spec) { s.Env = []string{"novalue"} },
		"no memory":     func(s *Spec) { s.Memory = 0 },
	} {
		s := good
		mut(&s)
		if s.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRedactorHidesOverlappingSecrets(t *testing.T) {
	r := Redactor([]string{"SHORT=abcd", "LONG=abcdefgh", "PEM=first line\nsecond line"})
	if got := r.Replace("x abcdefgh abcd second line"); got != "x [REDACTED] [REDACTED] [REDACTED]" {
		t.Errorf("%q", got)
	}
}
