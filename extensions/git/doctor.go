package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
)

// Codes of the git doctor check.
const (
	// CodeCheckoutMissing is a checkout folder that isn't there.
	CodeCheckoutMissing = "checkout_missing"
	// CodeCheckoutNotClone is one that isn't the root of a git work tree.
	CodeCheckoutNotClone = "checkout_not_a_clone"
	// CodeCheckoutUnreadable is one git can't use, for a reason of its own
	// (it has another owner, say), or that git gave no answer about.
	CodeCheckoutUnreadable = "checkout_unreadable"
)

// checkBound ends the check before the host stops waiting for it (20 seconds),
// so a checkout that doesn't answer is named rather than the check lost.
const checkBound = 15 * time.Second

// Check is doctor's view of the checkouts the config's git bindings name: each
// must be the root of a git clone, or no run is given a workspace from it. It
// resolves them as an acquisition does, and changes nothing. Validation
// (ValidateConfig) leaves this to doctor, because a config may be written on
// one machine for another.
func Check(ctx context.Context, cfg protocol.CheckConfig) protocol.CheckRunResult {
	ctx, cancel := context.WithTimeout(ctx, checkBound)
	defer cancel()
	p := &Provider{o: Options{BaseDir: cfg.Dir, Environ: os.Environ, Git: "git"}}
	out := protocol.CheckRunResult{OK: true, Status: "ok", Code: "ok"}
	seen := map[string]checkoutFault{}
	n := 0
	for _, s := range cfg.Scopes {
		for _, b := range s.Bindings {
			if b.Resource == nil || b.Resource.Provider != Type {
				continue
			}
			c, err := ParseConfig(b.Resource.Config)
			if err != nil || c.Checkout == "" {
				continue // Refused by config check, or cloned where the run executes.
			}
			n++
			dir := p.checkoutPath(c)
			f, ok := seen[dir]
			if !ok {
				f = p.checkoutFault(ctx, c)
				seen[dir] = f
			}
			name := s.ID + "/" + b.Name
			if f.code == "" {
				out.Items = append(out.Items, fmt.Sprintf("%s: workspaces come from %s", name, dir))
				continue
			}
			out.Items = append(out.Items, fmt.Sprintf("%s: checkout %s %s", name, dir, f.what))
			switch {
			case !f.unanswered && out.Status != "fail":
				out.OK, out.Status, out.Code = false, "fail", f.code
			case f.unanswered && out.Status == "ok":
				out.OK, out.Status, out.Code = false, "warn", f.code
			}
		}
	}
	switch {
	case n == 0:
		return protocol.CheckRunResult{OK: true, Status: "info", Code: "not_configured", Detail: "no binding's workspace comes from a checkout"}
	case out.Status == "fail":
		out.Detail = "a run of a binding whose checkout can't be used gets no workspace, so it fails"
	}
	return out
}

// checkoutFault is what keeps a checkout from being used, "" for nothing.
type checkoutFault struct {
	code string
	// what reads on from the folder's name, and says what to do.
	what string
	// unanswered is a git that was cut off, which says nothing against the
	// checkout.
	unanswered bool
}

func (p *Provider) checkoutFault(ctx context.Context, cfg Config) checkoutFault {
	const fix = "clone the repository there, or change checkout in the binding's resource config to where your clone is"
	if _, err := os.Stat(p.checkoutPath(cfg)); errors.Is(err, os.ErrNotExist) {
		return checkoutFault{code: CodeCheckoutMissing, what: "doesn't exist; " + fix}
	}
	_, err := p.toplevel(ctx, p.checkoutPath(cfg))
	switch {
	case err == nil:
		return checkoutFault{}
	case ctx.Err() != nil:
		return checkoutFault{code: CodeCheckoutUnreadable, what: "wasn't checked: git didn't answer in time", unanswered: true}
	case notRepository(err):
		return checkoutFault{code: CodeCheckoutNotClone, what: "isn't the root of a git clone; " + fix}
	}
	return checkoutFault{code: CodeCheckoutUnreadable, what: "can't be read: " + firstLine(err.Error())}
}
