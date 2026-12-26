package agent

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/wellavelino/vx-ramify/internal/fork"
)

func TestAgentServerBranchDiffAndExtractFix(t *testing.T) {
	now := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	ids := map[string]string{}
	var destroyed []string

	s := &Server{
		Version: "test",
		Roles:   []string{"app", "db"},
		Prefix:  "a",
		Max:     4,
		Now:     func() time.Time { return now },
		Find:    func(name string) (string, error) { return ids[name], nil },
		Fork: func(_ context.Context, names []string) (time.Time, map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				ids[n] = "id-" + n
				out[n] = ids[n]
			}
			return now, out, nil
		},
		Branch: func(_ context.Context, _ string, names []string) (time.Time, map[string]string, error) {
			out := map[string]string{}
			for _, n := range names {
				ids[n] = "id-" + n
				out[n] = ids[n]
			}
			return now, out, nil
		},
		Exec: func(_ context.Context, _, _ string, out io.Writer, _ ...string) (int, error) {
			_, _ = io.WriteString(out, "ok\n")
			return 0, nil
		},
		Check: func(_ context.Context, _ string, _ time.Time, out io.Writer) (int, error) {
			_, _ = io.WriteString(out, "accepted\n")
			return 0, nil
		},
		Diff: func(_ context.Context, base, target string) (*fork.DiffResult, error) {
			return &fork.DiffResult{Base: base, Target: target}, nil
		},
		ExtractFix: func(_ context.Context, copyName, baseline string, jobs int) (*fork.ExtractResult, error) {
			if jobs < 1 {
				t.Errorf("expected jobs >= 1, got %d", jobs)
			}
			return &fork.ExtractResult{SourceCopy: copyName, Baseline: baseline, Verified: true}, nil
		},
		Destroy: func(_ context.Context, name string) error {
			delete(ids, name)
			destroyed = append(destroyed, name)
			return nil
		},
	}
	s.copies = map[string]*ownedCopy{}
	s.running = make(chan struct{}, maxRuns)
	s.checking = make(chan struct{}, maxRuns)

	ctx := context.Background()
	made, err := s.makeCopies(ctx, makeArgs{Count: 1})
	if err != nil || len(made.Copies) != 1 || made.Copies[0] != "a-1" {
		t.Fatalf("makeCopies: %+v, %v", made, err)
	}
	// Rate limit should block a second immediate make_copies, but branch_copy is allowed!
	if _, err := s.makeCopies(ctx, makeArgs{Count: 1}); err == nil {
		t.Fatal("expected rate limit on immediate second make_copies")
	}
	br, err := s.branchCopy(ctx, branchArgs{From: "a-1", Count: 2})
	if err != nil || len(br.Copies) != 2 || br.Parent != "a-1" {
		t.Fatalf("branchCopy: %+v, %v", br, err)
	}
	if _, err := s.run(ctx, runArgs{Copy: "a-2", Machine: "db", Command: "true"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	chk, err := s.check(ctx, copyArgs{Copy: "a-2"})
	if err != nil || !chk.Passed {
		t.Fatalf("check: %+v, %v", chk, err)
	}
	ext, err := s.extractFix(ctx, extractArgs{Copy: "a-2"})
	if err != nil || !ext.Verified || ext.Baseline != "a-1" {
		t.Fatalf("extractFix: %+v, %v", ext, err)
	}
	if _, err := s.throwAway(ctx, copiesArgs{Copies: []string{"a-2", "a-3"}}); err != nil {
		t.Fatalf("throwAway: %v", err)
	}
	if len(destroyed) != 2 {
		t.Fatalf("destroyed = %v", destroyed)
	}

	// Verify extract_fix enforces the --max budget (needs 1 free slot for trial branches).
	s.Max = 1 // currently holding a-1, so 0 free slots
	if _, err := s.extractFix(ctx, extractArgs{Copy: "a-1", Baseline: "a-1"}); err == nil {
		t.Fatal("expected extract_fix to fail when --max copy budget is full")
	}
}
