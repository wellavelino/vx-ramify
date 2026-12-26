// Package agent exposes vx-ramify's live-system branching, verification, diffing,
// and delta-debugged fix extraction as an MCP server for AI coding/SRE agents.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wellavelino/vx-ramify/internal/fork"
)

const (
	betweenForks      = time.Minute
	defaultRun        = 2 * time.Minute
	maxRun            = 10 * time.Minute
	extractFixTimeout = 15 * time.Minute
	maxRuns           = 16
	maxOutput         = 20_000
	cleanupTime       = 5 * time.Minute
)

// Server serves one AI agent session over MCP stdio.
// The agent can only inspect and mutate copies it created during this session;
// it never touches production machines directly.
type Server struct {
	Version     string
	Roles       []string // machine roles in each copy (e.g. app, redis, db)
	Prefix      string   // generated copy prefix (<prefix>-1, <prefix>-2, ...)
	Max         int      // maximum simultaneous copies owned by this session
	Keep        bool     // keep copies after the agent disconnects
	SerialCheck bool     // serialize check calls if check uses fixed ports
	Now         func() time.Time
	Logf        func(format string, args ...any)

	Find       func(name string) (id string, err error)
	Fork       func(ctx context.Context, names []string) (takenAt time.Time, ids map[string]string, err error)
	Branch     func(ctx context.Context, from string, names []string) (takenAt time.Time, ids map[string]string, err error)
	Exec       func(ctx context.Context, copyName, role string, out io.Writer, argv ...string) (int, error)
	Destroy    func(ctx context.Context, name string) error
	Check      func(ctx context.Context, copyName string, takenAt time.Time, out io.Writer) (int, error)
	Diff       func(ctx context.Context, base, target string) (*fork.DiffResult, error)
	ExtractFix func(ctx context.Context, copyName, baseline string, jobs int) (*fork.ExtractResult, error)

	mu       sync.Mutex
	copies   map[string]*ownedCopy
	next     int
	forking  int
	lastFork time.Time
	checking chan struct{}
	running  chan struct{}
	calls    sync.WaitGroup
}

type ownedCopy struct {
	id      string
	parent  string
	takenAt time.Time
	broken  bool
}

type (
	noArgs   struct{}
	makeArgs struct {
		Count int `json:"count" jsonschema:"how many copies to make from the live system at one moment"`
	}
	branchArgs struct {
		From  string `json:"from" jsonschema:"existing copy name to branch from (zero pause on production)"`
		Count int    `json:"count" jsonschema:"how many child branches to create"`
	}
	runArgs struct {
		Copy    string `json:"copy"`
		Machine string `json:"machine"`
		Command string `json:"command" jsonschema:"shell command line executed as root via sh -c"`
		Seconds int    `json:"timeout_seconds,omitempty" jsonschema:"timeout in seconds (default 120, max 600)"`
	}
	copyArgs struct {
		Copy string `json:"copy"`
	}
	copiesArgs struct {
		Copies []string `json:"copies"`
	}
	diffArgs struct {
		Base   string `json:"base" jsonschema:"baseline copy name"`
		Target string `json:"target" jsonschema:"modified copy name"`
	}
	extractArgs struct {
		Copy     string `json:"copy" jsonschema:"repaired copy whose command ledger should be minimized"`
		Baseline string `json:"baseline,omitempty" jsonschema:"untouched baseline copy to branch trials from (defaults to copy's parent)"`
	}
)

type copiesOut struct {
	Copies   []string  `json:"copies"`
	Parent   string    `json:"parent,omitempty"`
	Machines []string  `json:"machines"`
	TakenAt  time.Time `json:"taken_at"`
}

type listedCopy struct {
	Name    string    `json:"name"`
	Parent  string    `json:"parent,omitempty"`
	TakenAt time.Time `json:"taken_at"`
	Broken  bool      `json:"broken,omitempty"`
}

type listOut struct {
	Copies   []listedCopy `json:"copies"`
	Machines []string     `json:"machines"`
	Max      int          `json:"max_copies"`
}

type commandOut struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Cut      bool   `json:"cut,omitempty"`
}

type checkOut struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
	Cut    bool   `json:"cut,omitempty"`
}

type destroyedOut struct {
	Destroyed []string `json:"destroyed"`
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) mcpServer(ctx context.Context) *mcp.Server {
	about := fmt.Sprintf(`Isolated live-memory copies of a running multi-VM system (%s), with open inter-VM TCP connections preserved. Nothing run in a copy touches production.

Workflow:
1. Call make_copies to snapshot the running system (keep one untouched copy as a baseline, or branch from it).
2. Call branch_copy to fork an existing copy into parallel experiments with ZERO pause on production.
3. Call run to inspect and repair a copy. Every command is recorded in the copy's ledger.
4. Call check to verify a copy with the external referee.
5. Call diff_copy or extract_fix to automatically delta-debug your commands down to the minimal proven repair script.
6. Throw away unneeded copies (at most %d copies may exist at once).`, strings.Join(s.Roles, ", "), s.Max)

	srv := mcp.NewServer(
		&mcp.Implementation{Name: "vx-ramify", Version: s.Version},
		&mcp.ServerOptions{Instructions: about, Capabilities: &mcp.ServerCapabilities{}},
	)
	addTool(ctx, s, srv, "make_copies", "Snapshot the live production machines together (memory, disks, open TCP connections). Production pauses briefly, so request needed copies at once.", s.makeCopies)
	if s.Branch != nil {
		addTool(ctx, s, srv, "branch_copy", "Fork an existing copy into new isolated child copies (RAM, disks, and live TCP preserved) with ZERO pause on production.", s.branchCopy)
	}
	addTool(ctx, s, srv, "list_copies", "List active copies created in this session.", s.listCopies)
	addTool(ctx, s, srv, "run", "Run a shell command as root inside one machine of a copy. Commands are recorded in the copy's ledger.", s.run)
	if s.Check != nil {
		addTool(ctx, s, srv, "check", "Verify a copy using the external referee command.", s.check)
	}
	if s.Diff != nil {
		addTool(ctx, s, srv, "diff_copy", "Diff running processes, open TCP connections, modified files, and command ledger between a baseline copy and a target copy.", s.diffCopy)
	}
	if s.ExtractFix != nil {
		addTool(ctx, s, srv, "extract_fix", "Run delta debugging (ddmin) over a passing copy's command ledger against fresh branches from baseline, returning the minimal verified repair script.", s.extractFix)
	}
	addTool(ctx, s, srv, "throw_away", "Destroy one or more copies created in this session.", s.throwAway)
	return srv
}

func addTool[In, Out any](ctx context.Context, s *Server, srv *mcp.Server, name, about string, f func(context.Context, In) (Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: about}, func(call context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var none Out
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return nil, none, errors.New("vx-ramify is stopping")
		}
		s.calls.Add(1)
		s.mu.Unlock()
		defer s.calls.Done()
		call, cancel := context.WithCancel(call)
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		out, err := f(call, in)
		if err != nil {
			return nil, none, err
		}
		return nil, out, nil
	})
}

// Run serves MCP on t until the client disconnects or ctx is canceled, then cleans up owned copies.
func (s *Server) Run(ctx context.Context, t mcp.Transport) error {
	s.copies = map[string]*ownedCopy{}
	s.running = make(chan struct{}, maxRuns)
	if s.SerialCheck {
		s.checking = make(chan struct{}, 1)
	} else {
		s.checking = make(chan struct{}, maxRuns)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	err := s.mcpServer(ctx).Run(ctx, t)
	cancel()
	s.calls.Wait()

	if !s.Keep {
		s.cleanupAll()
	}
	if err == nil || ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}

func (s *Server) reserveNames(count int, fromProd bool) ([]string, error) {
	if count < 1 {
		return nil, errors.New("count must be at least 1")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if fromProd && !s.lastFork.IsZero() && s.now().Sub(s.lastFork) < betweenForks {
		wait := (betweenForks - s.now().Sub(s.lastFork)).Round(time.Second)
		return nil, fmt.Errorf("production was forked recently; wait %s or use branch_copy on an existing copy", wait)
	}
	if len(s.copies)+s.forking+count > s.Max {
		return nil, fmt.Errorf("cannot hold more than %d copies at once (have %d, in-flight %d); throw away unused copies first", s.Max, len(s.copies), s.forking)
	}
	names := make([]string, 0, count)
	for len(names) < count {
		s.next++
		cand := fmt.Sprintf("%s-%d", s.Prefix, s.next)
		if s.Find != nil {
			id, err := s.Find(cand)
			if err != nil {
				return nil, err
			}
			if id != "" {
				continue
			}
		}
		names = append(names, cand)
	}
	s.forking += count
	if fromProd {
		s.lastFork = s.now()
	}
	return names, nil
}

func (s *Server) finishFork(names []string, parent string, takenAt time.Time, ids map[string]string, err error) (copiesOut, error) {
	s.mu.Lock()
	s.forking -= len(names)
	var ready []string
	for _, n := range names {
		if id := ids[n]; id != "" {
			s.copies[n] = &ownedCopy{id: id, parent: parent, takenAt: takenAt, broken: err != nil}
			if err == nil {
				ready = append(ready, n)
			}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return copiesOut{}, err
	}
	return copiesOut{
		Copies:   ready,
		Parent:   parent,
		Machines: slices.Clone(s.Roles),
		TakenAt:  takenAt,
	}, nil
}

func (s *Server) makeCopies(ctx context.Context, in makeArgs) (copiesOut, error) {
	names, err := s.reserveNames(in.Count, true)
	if err != nil {
		return copiesOut{}, err
	}
	s.logf("make_copies: %s", strings.Join(names, ", "))
	takenAt, ids, err := s.Fork(ctx, names)
	return s.finishFork(names, "", takenAt, ids, err)
}

func (s *Server) branchCopy(ctx context.Context, in branchArgs) (copiesOut, error) {
	if _, err := s.requireOwned(in.From, false); err != nil {
		return copiesOut{}, err
	}
	names, err := s.reserveNames(in.Count, false)
	if err != nil {
		return copiesOut{}, err
	}
	s.logf("branch_copy %s -> %s", in.From, strings.Join(names, ", "))
	takenAt, ids, err := s.Branch(ctx, in.From, names)
	return s.finishFork(names, in.From, takenAt, ids, err)
}

func (s *Server) listCopies(_ context.Context, _ noArgs) (listOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []listedCopy
	for name, c := range s.copies {
		list = append(list, listedCopy{Name: name, Parent: c.parent, TakenAt: c.takenAt, Broken: c.broken})
	}
	slices.SortFunc(list, func(a, b listedCopy) int { return strings.Compare(a.Name, b.Name) })
	return listOut{Copies: list, Machines: slices.Clone(s.Roles), Max: s.Max}, nil
}

func (s *Server) run(ctx context.Context, in runArgs) (commandOut, error) {
	if _, err := s.requireOwned(in.Copy, false); err != nil {
		return commandOut{}, err
	}
	if !slices.Contains(s.Roles, in.Machine) {
		return commandOut{}, fmt.Errorf("unknown machine %q (available: %s)", in.Machine, strings.Join(s.Roles, ", "))
	}
	dur := defaultRun
	if in.Seconds > 0 {
		dur = min(time.Duration(in.Seconds)*time.Second, maxRun)
	}
	select {
	case s.running <- struct{}{}:
		defer func() { <-s.running }()
	case <-ctx.Done():
		return commandOut{}, ctx.Err()
	}
	runCtx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	out := newCappedWriter(maxOutput)
	code, err := s.Exec(runCtx, in.Copy, in.Machine, out, "sh", "-c", in.Command)
	if err != nil {
		return commandOut{}, err
	}
	text, cut := out.String()
	return commandOut{ExitCode: code, Output: text, Cut: cut}, nil
}

func (s *Server) check(ctx context.Context, in copyArgs) (checkOut, error) {
	oc, err := s.requireOwned(in.Copy, false)
	if err != nil {
		return checkOut{}, err
	}
	select {
	case s.checking <- struct{}{}:
		defer func() { <-s.checking }()
	case <-ctx.Done():
		return checkOut{}, ctx.Err()
	}
	out := newCappedWriter(maxOutput)
	code, err := s.Check(ctx, in.Copy, oc.takenAt, out)
	if err != nil {
		return checkOut{}, err
	}
	text, cut := out.String()
	return checkOut{Passed: code == 0, Output: text, Cut: cut}, nil
}

func (s *Server) diffCopy(ctx context.Context, in diffArgs) (*fork.DiffResult, error) {
	if _, err := s.requireOwned(in.Base, false); err != nil {
		return nil, err
	}
	if _, err := s.requireOwned(in.Target, false); err != nil {
		return nil, err
	}
	return s.Diff(ctx, in.Base, in.Target)
}

func (s *Server) extractFix(ctx context.Context, in extractArgs) (*fork.ExtractResult, error) {
	oc, err := s.requireOwned(in.Copy, false)
	if err != nil {
		return nil, err
	}
	base := in.Baseline
	if base == "" {
		base = oc.parent
	}
	if base == "" {
		return nil, errors.New("provide baseline copy name (or branch from a baseline copy first)")
	}
	if _, err := s.requireOwned(base, false); err != nil {
		return nil, err
	}
	// Reserve up to 2 slots (1 when --serial-check is set) in the session's
	// --max budget for ddmin's concurrent ephemeral trial branches.
	s.mu.Lock()
	free := s.Max - (len(s.copies) + s.forking)
	if free < 1 {
		have, inflight := len(s.copies), s.forking
		s.mu.Unlock()
		return nil, fmt.Errorf("extract_fix needs 1 free copy slot for trial branches (have %d, in-flight %d, max %d); throw away unused copies first", have, inflight, s.Max)
	}
	jobs := min(2, free)
	if s.SerialCheck {
		jobs = 1
	}
	s.forking += jobs
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.forking -= jobs
		s.mu.Unlock()
	}()

	// Honor --serial-check so extract_fix never collides with concurrent check calls.
	select {
	case s.checking <- struct{}{}:
		defer func() { <-s.checking }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	extCtx, cancel := context.WithTimeout(ctx, extractFixTimeout)
	defer cancel()
	return s.ExtractFix(extCtx, in.Copy, base, jobs)
}

func (s *Server) throwAway(ctx context.Context, in copiesArgs) (destroyedOut, error) {
	if len(in.Copies) == 0 {
		return destroyedOut{}, errors.New("provide at least one copy name")
	}
	var destroyed []string
	var errs []error
	for _, n := range in.Copies {
		if _, err := s.requireOwned(n, true); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.Destroy(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
			continue
		}
		s.mu.Lock()
		delete(s.copies, n)
		s.mu.Unlock()
		destroyed = append(destroyed, n)
	}
	if len(errs) > 0 {
		return destroyedOut{Destroyed: destroyed}, errors.Join(errs...)
	}
	return destroyedOut{Destroyed: destroyed}, nil
}

func (s *Server) requireOwned(name string, allowBroken bool) (*ownedCopy, error) {
	s.mu.Lock()
	oc, ok := s.copies[name]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("copy %q is not owned by this session", name)
	}
	if oc.broken && !allowBroken {
		return nil, fmt.Errorf("copy %q failed to start cleanly; throw it away", name)
	}
	if s.Find != nil {
		id, err := s.Find(name)
		if err != nil {
			return nil, err
		}
		if id != oc.id {
			return nil, fmt.Errorf("copy %q was removed or replaced outside this session", name)
		}
	}
	return oc, nil
}

func (s *Server) cleanupAll() {
	s.mu.Lock()
	names := make([]string, 0, len(s.copies))
	for n := range s.copies {
		names = append(names, n)
	}
	s.mu.Unlock()
	if len(names) == 0 {
		return
	}
	clean, cancel := context.WithTimeout(context.Background(), cleanupTime)
	defer cancel()
	for _, n := range names {
		if err := s.Destroy(clean, n); err != nil {
			s.logf("cleanup %s failed: %v", n, err)
		}
	}
}

// cappedWriter bounds memory to max bytes by retaining the first half and a
// rolling window of the last half, safe for concurrent Write calls.
type cappedWriter struct {
	mu   sync.Mutex
	half int
	head bytes.Buffer
	tail []byte
	cut  bool
}

func newCappedWriter(max int) *cappedWriter {
	return &cappedWriter{half: max / 2}
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	orig := len(p)
	if rem := w.half - w.head.Len(); rem > 0 {
		take := min(rem, len(p))
		w.head.Write(p[:take])
		p = p[take:]
	}
	if len(p) > 0 {
		if len(w.tail)+len(p) > w.half {
			w.cut = true
			if len(p) >= w.half {
				w.tail = append(w.tail[:0], p[len(p)-w.half:]...)
			} else {
				drop := len(w.tail) + len(p) - w.half
				w.tail = append(w.tail[:0], w.tail[drop:]...)
				w.tail = append(w.tail, p...)
			}
		} else {
			w.tail = append(w.tail, p...)
		}
	}
	return orig, nil
}

func (w *cappedWriter) String() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.cut {
		return w.head.String() + string(w.tail), false
	}
	return w.head.String() + "\n... [output truncated] ...\n" + string(w.tail), true
}
