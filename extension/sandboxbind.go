package extension

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
)

// SandboxBinding is the host's half of one attempt's sandbox (B09): what
// BindSandbox needs to merge an executor's needs with the resource's and the
// host's protected set, and to pin the plan.
type SandboxBinding struct {
	// Provider and Config are the binding's sandbox. A nil Provider binds
	// a broker that can only refuse new launches (Adopt still checks the
	// pinned plan), for a binding that no longer declares a sandbox.
	Provider SandboxProvider
	Owner    ResourceOwner
	Config   domain.Payload
	// Protected are the host's protected roots (the state directory, the
	// config file): denied, whatever the policy grants. Beneath them a
	// process may write only its own run directory and workspace, and read
	// only those and Shared.
	Protected []string
	// Shared are paths beneath Protected a process may read: the
	// execution's toolbelt directory and the published playbooks.
	Shared []string
	// Held gives the paths the host holds read-only whatever the policy
	// grants (SandboxPolicy.Held). Only a launch asks, and an error refuses
	// it: adopting a process that already runs in its sandbox needs none of
	// this, so it never waits on the operator's files.
	Held func() ([]HeldPath, error)
	// RunRoot is the executor's runs directory: a launch's RunDir must be
	// a directory beneath it, reached without symbolic links.
	RunRoot string
	// Toolbelt is the execution's toolbelt socket path, if it has one.
	Toolbelt string
	// Records is the host-owned directory this execution's plans are kept
	// in, beneath Protected and outside every grant.
	Records string
	// Pin records a plan with the attempt's open segment, durably, before
	// the plan is returned. An error fails the launch.
	Pin func(SandboxPlan) error
	// Pinned is the digest of the plan a recovering segment was launched
	// under, "" when it ran unsandboxed.
	Pinned string
	// MaxScan bounds the hard-link check's walk of the workspace (default
	// 1,000,000 entries); a larger workspace can't be checked and is
	// refused.
	MaxScan int
	// Phase, when set, records a step of the launch for the attempt's
	// history: it is called as the step begins and the function it returns
	// as it ends, with the step's error.
	Phase func(name string) func(error)
}

// BoundSandbox is a SandboxBroker bound to one attempt. Its Resources wraps
// the attempt's resource broker, so the workspace the executor acquires is
// acquired for a sandbox and its needs reach the plan.
type BoundSandbox struct {
	b        SandboxBinding
	mu       sync.Mutex
	resource *Resource
}

// BindSandbox binds a sandbox provider to one attempt. Hosts call it;
// executors only see the broker.
func BindSandbox(b SandboxBinding) *BoundSandbox {
	if b.MaxScan <= 0 {
		b.MaxScan = defaultMaxScan
	}
	return &BoundSandbox{b: b}
}

// Resources wraps the attempt's resource broker: every acquisition is
// marked Sandboxed, and the resource acquired is kept for the plan.
func (s *BoundSandbox) Resources(r ResourceBroker) ResourceBroker {
	if r == nil {
		return nil
	}
	return sandboxedResources{r, s.keep}
}

// sandboxedResources marks every acquisition Sandboxed and hands what was
// acquired to keep, for a broker's plan.
type sandboxedResources struct {
	r    ResourceBroker
	keep func(*Resource)
}

func (w sandboxedResources) Acquire(ctx context.Context, req ResourceRequest) (Resource, error) {
	req.Sandboxed = true
	res, err := w.r.Acquire(ctx, req)
	if err == nil && res.Dir != "" {
		w.keep(&res)
	}
	return res, err
}
func (w sandboxedResources) Lookup(ctx context.Context, ref string) (Resource, error) {
	res, err := w.r.Lookup(ctx, ref)
	if err == nil && res.Dir != "" {
		w.keep(&res)
	}
	return res, err
}
func (s *BoundSandbox) keep(res *Resource) {
	s.mu.Lock()
	s.resource = res
	s.mu.Unlock()
}

// The root stub, given the plan's record directory, records the sandbox root's
// pid there, puts a pipe in place of each of its outputs that is a file, then
// execs the provider's argv in its place.
//
// The files are the host's records, which the sandbox denies. A process that
// inherits one could still cut it short, and on macOS Seatbelt refuses fstat on
// it, which Node calls on 0 to 2 as it starts and aborts on. What the process
// writes is copied into the file by a cat outside the sandbox. The cat is in the
// wrapper's process group but no child of the wrapper, since a provider's Adopt
// refuses a wrapper that runs anything beside the root. It ignores a stop's TERM
// and ends once nothing holds the pipe, so what a process says as it is stopped
// is kept. Outputs that are one file share one pipe, to keep the order they were
// written in.
//
// A shell can only give itself a pipe by name. Seatbelt goes by where it was
// made even once it is unlinked, so that is the record directory, which the
// sandbox may read. The stub sets no variable, since one the child's
// environment has would reach the child changed, and finds its tools with
// command -p, since the environment's PATH is the child's.
const sandboxRoot = `relay() {
  command -p rm -f "$1/output" && command -p mkfifo -m 600 "$1/output" || exit
  (trap '' HUP INT TERM; command -p cat <"$1/output" >&$2 2>/dev/null &)
  case $2 in 1) exec >"$1/output" ;; 2) exec 2>"$1/output" ;; esac
  command -p rm -f "$1/output"
}
printf '%s\n' "$$" > "$1/root.tmp" && command -p mv -f "$1/root.tmp" "$1/root" || exit
if [ -f /dev/fd/1 ] && [ /dev/fd/1 -ef /dev/fd/2 ]; then
  relay "$1" 1; exec 2>&1
else
  [ ! -f /dev/fd/1 ] || relay "$1" 1
  [ ! -f /dev/fd/2 ] || relay "$1" 2
fi
shift; exec "$@"`

// sandboxRecord is a plan as kept in its record directory: everything the
// digest covers, never the environment.
type sandboxRecord struct {
	Digest  string         `json:"digest"`
	Argv    []string       `json:"argv"`
	Signals string         `json:"signals"`
	Summary string         `json:"summary"`
	Data    domain.Payload `json:"data"`
}

// SandboxDigest pins a plan: its argv and its effective policy.
func SandboxDigest(argv []string, data domain.Payload) string {
	b, _ := json.Marshal(struct {
		Argv []string       `json:"argv"`
		Data domain.Payload `json:"data"`
	}{argv, data})
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *BoundSandbox) Plan(ctx context.Context, needs SandboxNeeds, l SandboxLaunch) (SandboxPlan, error) {
	b := s.b
	if b.Provider == nil {
		return SandboxPlan{}, fmt.Errorf("%w: the binding no longer declares a sandbox", ErrSandboxUnavailable)
	}
	if len(l.Argv) == 0 || !filepath.IsAbs(l.Dir) || !filepath.IsAbs(l.RunDir) || b.Records == "" || b.Pin == nil {
		return SandboxPlan{}, fmt.Errorf("%w: incomplete launch", ErrSandboxUnavailable)
	}
	s.mu.Lock()
	res := s.resource
	s.mu.Unlock()
	g, err := GuardLaunch(LaunchGuard{Protected: b.Protected, Shared: b.Shared, RunRoot: b.RunRoot, Toolbelt: b.Toolbelt, Records: b.Records,
		MaxScan: b.MaxScan, Dir: l.Dir, RunDir: l.RunDir, Resource: res, Needs: needs})
	if err != nil {
		return SandboxPlan{}, err
	}
	workspace, run := g.Workspace, g.Run
	sum := sha256.Sum256([]byte(run))
	dir := filepath.Join(b.Records, hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return SandboxPlan{}, fmt.Errorf("%w: %v", ErrSandboxUnavailable, err)
	}
	held, err := heldNow(b.Held)
	if err != nil {
		return SandboxPlan{}, err
	}
	merged := needs.Merge(g.Resource)
	merged.Read = append(merged.Read, g.Shared...)
	// The process's output pipes are made here (sandboxRoot).
	if !Within(CanonicalPath(dir), g.Shared) {
		merged.Read = append(merged.Read, dir)
	}
	merged.Deny = append(merged.Deny, g.Protected...)
	merged.ReadOnly = append(merged.ReadOnly, heldPaths(held)...)
	merged = canonicalNeeds(merged)
	paths := SandboxPaths{Workspace: workspace, Run: run, Toolbelt: b.Toolbelt, Records: dir}
	l.Dir, l.RunDir = workspace, run
	end := phase(b.Phase, "sandbox plan")
	p, err := b.Provider.Plan(ctx, b.Owner, SandboxPolicy{Config: b.Config, Paths: paths, Held: held}, merged, l)
	end(err)
	if err != nil {
		return SandboxPlan{}, err
	}
	if len(p.Argv) == 0 || len(p.Data.Data) == 0 || (p.Signals != SandboxTerm && p.Signals != SandboxKill) {
		return SandboxPlan{}, fmt.Errorf("%w: the provider returned an incomplete plan", ErrSandboxUnavailable)
	}
	p.Argv = append([]string{"/bin/sh", "-c", sandboxRoot, "open-conduit-sandbox", dir}, p.Argv...)
	p.Digest = SandboxDigest(p.Argv, p.Data)
	rec, _ := json.Marshal(sandboxRecord{Digest: p.Digest, Argv: p.Argv, Signals: p.Signals, Summary: p.Summary, Data: p.Data})
	_ = os.Remove(filepath.Join(dir, "root"))
	if err := writeOnce(filepath.Join(dir, "plan.json"), rec); err != nil {
		return SandboxPlan{}, fmt.Errorf("%w: could not record the plan: %v", ErrSandboxUnavailable, err)
	}
	if err := b.Pin(p); err != nil {
		return SandboxPlan{}, fmt.Errorf("%w: could not pin the plan: %v", ErrSandboxUnavailable, err)
	}
	return p, nil
}

func (s *BoundSandbox) Adopt(ctx context.Context, parent int) error {
	b := s.b
	if b.Pinned == "" {
		return errors.New("the segment was launched without a sandbox")
	}
	plan, root, err := pinnedPlan(b.Records, b.Pinned)
	if err != nil {
		return err
	}
	if b.Provider == nil {
		return errors.New("the sandbox provider is not available to prove the boundary")
	}
	return b.Provider.Adopt(ctx, plan, parent, root)
}

// pinnedPlan is the plan with digest pinned as an execution's records keep
// it, without the root stub, and the pid the stub recorded: 0 while it hasn't.
func pinnedPlan(records, pinned string) (SandboxPlan, int, error) {
	if records == "" {
		return SandboxPlan{}, 0, errors.New("no sandbox records")
	}
	entries, err := os.ReadDir(records)
	if err != nil {
		return SandboxPlan{}, 0, err
	}
	for _, e := range entries {
		dir := filepath.Join(records, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "plan.json"))
		if err != nil {
			continue
		}
		var rec sandboxRecord
		if json.Unmarshal(raw, &rec) != nil || rec.Digest != pinned {
			continue
		}
		// The record must still be the plan the segment was pinned to.
		if len(rec.Argv) < 5 || SandboxDigest(rec.Argv, rec.Data) != pinned {
			return SandboxPlan{}, 0, errors.New("the sandbox record does not match the pinned plan")
		}
		root := 0
		if raw, err := os.ReadFile(filepath.Join(dir, "root")); err == nil {
			if root, err = strconv.Atoi(strings.TrimSpace(string(raw))); err != nil || root <= 1 {
				return SandboxPlan{}, 0, errors.New("unreadable sandbox root")
			}
		}
		return SandboxPlan{Argv: rec.Argv[5:], Digest: rec.Digest, Signals: rec.Signals, Summary: rec.Summary, Data: rec.Data}, root, nil
	}
	return SandboxPlan{}, 0, errors.New("no sandbox record for the pinned plan")
}

// StopSandbox is the host's stop for the sandbox a segment was launched in,
// for when its executor couldn't show it had stopped the segment itself: TERM
// to the process group the sandbox's root is in, which the executor's wrapper
// leads, and KILL once grace has passed. Nothing is signalled unless p proves,
// as for an adoption, that the group runs the pinned plan and nothing else. It
// returns nil once the group is gone, or was never there.
func StopSandbox(ctx context.Context, p SandboxProvider, records, pinned string, grace time.Duration) error {
	plan, root, err := pinnedPlan(records, pinned)
	if err != nil || root == 0 {
		return err
	}
	group, err := processGroup(root)
	if err != nil || group == 0 {
		return err
	}
	if p == nil {
		return errors.New("the sandbox provider is not available to prove the boundary")
	}
	if err := p.Adopt(ctx, plan, group, root); err != nil {
		return err
	}
	// The pid was the sandbox's while it was proved; one that has moved group
	// since is another process.
	if now, err := processGroup(root); err != nil || now != group {
		return err
	}
	for _, step := range []struct {
		kill bool
		wait time.Duration
	}{{false, grace}, {true, 5 * time.Second}} {
		if err := signalGroup(group, step.kill); err != nil {
			return err
		}
		for until := time.Now().Add(step.wait); time.Now().Before(until); {
			if !groupAlive(group) {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	return errors.New("the sandbox still runs after its stop")
}

// writeOnce writes a read-only file in place of any earlier one.
func writeOnce(path string, data []byte) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, data, 0o400); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// phase begins a launch step through record, or does nothing without one.
func phase(record func(string) func(error), name string) func(error) {
	if record == nil {
		return func(error) {}
	}
	return record(name)
}
