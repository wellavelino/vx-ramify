package fork

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDDMinFindsMinimalSubset(t *testing.T) {
	// 12 commands where only indices 4 and 9 are strictly required together
	// (simulating an AI agent running 10 diagnostic commands + 2 real fix steps).
	all := make([]int, 12)
	for i := range all {
		all[i] = i
	}
	trials := 0
	got, err := ddmin(all, func(cand []int) (bool, error) {
		trials++
		return slices.Contains(cand, 4) && slices.Contains(cand, 9), nil
	})
	if err != nil {
		t.Fatalf("ddmin: %v", err)
	}
	if !slices.Equal(got, []int{4, 9}) {
		t.Fatalf("ddmin = %v, want [4 9]", got)
	}
	if trials > 25 {
		t.Fatalf("ddmin took too many trials: %d", trials)
	}
}

func TestDDMinFindsSingleStep(t *testing.T) {
	all := make([]int, 16)
	for i := range all {
		all[i] = i
	}
	got, err := ddmin(all, func(cand []int) (bool, error) {
		return slices.Contains(cand, 11), nil
	})
	if err != nil {
		t.Fatalf("ddmin: %v", err)
	}
	if !slices.Equal(got, []int{11}) {
		t.Fatalf("ddmin = %v, want [11]", got)
	}
}

func TestRenderFixScriptAndDiffSets(t *testing.T) {
	originals := []OriginMachine{
		{Role: "db", Instance: "m_db01", Name: "db"},
	}
	steps := []LedgerEntry{
		{Role: "db", Argv: []string{"psql", "-U", "postgres", "-d", "shop", "-c", "SELECT pg_terminate_backend(123)"}},
	}
	script := RenderFixScript(originals, steps)
	if !strings.Contains(script, "vx machine exec m_db01 --no-terminal -- psql -U postgres -d shop -c 'SELECT pg_terminate_backend(123)'") {
		t.Fatalf("unexpected script:\n%s", script)
	}

	added, removed := diffStringSets([]string{"shopdemo serve", "shopdemo stock-count"}, []string{"shopdemo serve", "worker"})
	if !slices.Equal(added, []string{"worker"}) || !slices.Equal(removed, []string{"shopdemo stock-count"}) {
		t.Fatalf("diffStringSets: added=%v removed=%v", added, removed)
	}
}

func TestDivergedLedgerAndBoundedOutput(t *testing.T) {
	base := []LedgerEntry{
		{Seq: 1, Role: "app", Argv: []string{"ps"}},
		{Seq: 2, Role: "db", Argv: []string{"ls"}},
	}
	target := []LedgerEntry{
		{Seq: 1, Role: "app", Argv: []string{"ps"}},
		{Seq: 2, Role: "db", Argv: []string{"ls"}},
		{Seq: 3, Role: "db", Argv: []string{"psql", "-c", "SELECT 1"}},
	}
	got := divergedLedger(base, target)
	if len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("divergedLedger = %+v, want only seq 3", got)
	}

	out := &boundedOutput{limit: 10}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _ = out.Write([]byte("123456"))
		})
	}
	wg.Wait()
	s := out.String()
	if !strings.Contains(s, "[output truncated]") || len(s) > 40 {
		t.Fatalf("boundedOutput = %q", s)
	}
}

func TestDDMinParallelCancelsSlowSibling(t *testing.T) {
	all := []int{0, 1, 2, 3, 4, 5, 6, 7}
	var canceled atomic.Int32
	start := time.Now()
	got, err := ddminParallel(context.Background(), all, 2, func(ctx context.Context, cand []int) (bool, error) {
		if slices.Contains(cand, 6) {
			return true, nil
		}
		// Failing subsets wait up to 5s unless canceled by a passing sibling.
		select {
		case <-ctx.Done():
			canceled.Add(1)
			return false, ctx.Err()
		case <-time.After(5 * time.Second):
			return false, nil
		}
	})
	if err != nil {
		t.Fatalf("ddminParallel: %v", err)
	}
	if !slices.Equal(got, []int{6}) {
		t.Fatalf("ddminParallel = %v, want [6]", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected slow failing siblings to be canceled quickly, took %s", elapsed)
	}
	if canceled.Load() == 0 {
		t.Fatal("expected at least one slow sibling to observe round cancellation")
	}
}
