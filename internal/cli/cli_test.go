package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/vx-ramify/internal/run"
)

type stubRunner struct {
	fn func(ctx context.Context, c run.Cmd) error
}

func (s stubRunner) Run(ctx context.Context, c run.Cmd) error { return s.fn(ctx, c) }

func TestCLIListEmptyAndDestroyRefusesWithoutYes(t *testing.T) {
	dir := t.TempDir()
	var out, errBuf bytes.Buffer
	a := &app{
		stdin:  strings.NewReader(""),
		stdout: &out,
		stderr: &errBuf,
		runner: stubRunner{fn: func(context.Context, run.Cmd) error { return nil }},
		now:    time.Now,
	}
	if code := a.execute([]string{"--state-dir", dir, "list"}); code != 0 {
		t.Fatalf("list exit=%d stderr=%s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "no copies" {
		t.Fatalf("list stdout=%q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := a.execute([]string{"--state-dir", dir, "--json", "destroy", "c1"}); code != 2 {
		t.Fatalf("destroy without --yes exit=%d, want 2", code)
	}
	var payload map[string]string
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil || payload["code"] != "refused" {
		t.Fatalf("unexpected json error: %s (%v)", out.String(), err)
	}
}

func TestCLIApplyDryRunUsageError(t *testing.T) {
	dir := t.TempDir()
	var out, errBuf bytes.Buffer
	a := &app{
		stdin:  strings.NewReader(""),
		stdout: &out,
		stderr: &errBuf,
		runner: stubRunner{fn: func(context.Context, run.Cmd) error { return io.EOF }},
		now:    time.Now,
	}
	if code := a.execute([]string{"--state-dir", dir, "apply"}); code != 2 {
		t.Fatalf("apply with no args exit=%d, want 2", code)
	}
}

func TestEscapeControlSanitizesTerminalSequences(t *testing.T) {
	in := "ok\tline\n\x1b[31mred\x1b[0m\r\x7f\u009b2J"
	got := escapeControl(in)
	if strings.ContainsAny(got, "\x1b\r\x7f\u009b") {
		t.Fatalf("control chars survived escapeControl: %q", got)
	}
	if !strings.Contains(got, "ok\tline\n") {
		t.Fatalf("tab/newline should be preserved: %q", got)
	}
}

func TestCLIExecWarnsOnPipedStdinUnlessNoRecord(t *testing.T) {
	dir := t.TempDir()
	copiesDir := filepath.Join(dir, "copies")
	if err := os.MkdirAll(copiesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cpJSON := `{"name":"c1","ready":true,"machines":[{"role":"db","instance":"m_db"}]}`
	if err := os.WriteFile(filepath.Join(copiesDir, "c1.json"), []byte(cpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	readAllRunner := stubRunner{fn: func(_ context.Context, c run.Cmd) error {
		if c.Stdin != nil {
			_, _ = io.ReadAll(c.Stdin)
		}
		return nil
	}}

	// 1. Non-empty stdin with recording enabled -> warning emitted.
	var out, errBuf bytes.Buffer
	a := &app{stdin: strings.NewReader("SELECT 1;\n"), stdout: &out, stderr: &errBuf, runner: readAllRunner, now: time.Now}
	if code := a.execute([]string{"--state-dir", dir, "exec", "c1", "db", "--", "psql"}); code != 0 {
		t.Fatalf("exec exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "stdin bytes are not recorded") {
		t.Fatalf("expected stdin warning, got stderr=%q", errBuf.String())
	}

	// 2. Empty stdin -> no warning.
	errBuf.Reset()
	a.stdin = strings.NewReader("")
	if code := a.execute([]string{"--state-dir", dir, "exec", "c1", "db", "--", "true"}); code != 0 {
		t.Fatalf("exec empty stdin exit=%d", code)
	}
	if strings.Contains(errBuf.String(), "stdin bytes are not recorded") {
		t.Fatalf("unexpected stdin warning on empty stdin: %q", errBuf.String())
	}

	// 3. Non-empty stdin with --no-record -> no warning.
	errBuf.Reset()
	a.stdin = strings.NewReader("SELECT 1;\n")
	if code := a.execute([]string{"--state-dir", dir, "exec", "--no-record", "c1", "db", "--", "psql"}); code != 0 {
		t.Fatalf("exec --no-record exit=%d", code)
	}
	if strings.Contains(errBuf.String(), "stdin bytes are not recorded") {
		t.Fatalf("unexpected stdin warning with --no-record: %q", errBuf.String())
	}
}
