package run

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLocalRunAndExitError(t *testing.T) {
	var out bytes.Buffer
	if err := (Local{}).Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "echo hi"}, Stdout: &out}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.TrimSpace(out.String()) != "hi" {
		t.Fatalf("stdout = %q, want hi", out.String())
	}

	err := (Local{}).Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "echo boom >&2; exit 7"}})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 7 || !strings.Contains(ee.Stderr, "boom") {
		t.Fatalf("got %T %v, want ExitError code 7 with boom", err, err)
	}
}

func TestLocalCancelOwnGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := (Local{}).Run(ctx, Cmd{Name: "sh", Args: []string{"-c", "sleep 10"}, OwnGroup: true})
	var ce *CanceledError
	if !errors.As(err, &ce) {
		t.Fatalf("got %T %v, want CanceledError", err, err)
	}
}

func TestTailLineBoundary(t *testing.T) {
	tail := NewTail(12)
	_, _ = tail.Write([]byte("first\nsecond\nthird\n"))
	got := tail.String()
	if !strings.HasPrefix(got, CutMarker+"\n") || !strings.HasSuffix(got, "third\n") {
		t.Fatalf("tail = %q", got)
	}
}

func TestLocalSharedStdoutStderrNoRace(t *testing.T) {
	var buf bytes.Buffer
	err := (Local{}).Run(context.Background(), Cmd{
		Name:   "sh",
		Args:   []string{"-c", "for i in $(seq 1 50); do echo out$i; echo err$i >&2; done"},
		Stdout: &buf,
		Stderr: &buf,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	s := buf.String()
	if !strings.Contains(s, "out50") || !strings.Contains(s, "err50") {
		t.Fatalf("missing expected combined output: %q", s)
	}
}
