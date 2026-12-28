package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// Operator controls added for engineering operation (03-05). Each is a thin
// wrapper over a management endpoint; none has a private path to state.

// toolbeltVars never reach an attached session: it is the operator's.
var toolbeltVars = []string{"OS_ENDPOINT=", "OS_TOKEN=", "OS_TOKEN_FILE="}

// RunAttached runs an attach command with the terminal, from the operator's
// own environment minus toolbelt credentials.
func RunAttached(argv []string, dir string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(argv) == 0 {
		return errors.New("empty attach command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		keep := true
		for _, p := range toolbeltVars {
			if strings.HasPrefix(kv, p) {
				keep = false
			}
		}
		if keep {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

// NewKey is a fresh idempotency key for an operator mutation.
func NewKey() string { return randomKey() }

// revised runs a revisioned control against the Work's current revision,
// refetching when a concurrent change made it stale (the host loop moves
// Work on its own).
func revised(c *client.Client, id string, fn func(cx context.Context, w client.Work) error) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		cx, cancel := ctx()
		var w client.Work
		if w, err = c.Work(cx, id); err == nil {
			err = fn(cx, w)
		}
		cancel()
		var api *client.Error
		if !errors.As(err, &api) || api.Code != "revision_conflict" {
			return err
		}
	}
	return err
}

// Attach holds the Work, fetches its attach command, runs it and releases
// the hold it placed when the session ends. Input that arrives meanwhile
// queues; the next attempt continues the attached session. keep leaves the
// hold in place.
func Attach(c *client.Client, id string, keep bool, run func(argv []string, dir string) error, notice io.Writer) error {
	// Only a hold this attach placed is released afterwards; an operator's
	// earlier hold stays. One that ends by itself (a usage limit's, a missing
	// secret's) would let an attempt start on the session meanwhile, so this one
	// takes its place.
	placed := false
	if err := revised(c, id, func(cx context.Context, w client.Work) error {
		if w.Hold != nil && w.Hold.Until == "" && w.Hold.Kind != client.HoldSecret {
			return nil
		}
		_, err := c.HoldWork(cx, id, w.Revision, "operator attach", randomKey())
		placed = err == nil
		return err
	}); err != nil {
		return err
	}
	release := func() error {
		if !placed {
			return nil
		}
		if keep {
			fmt.Fprintf(notice, "open-conduit: %s stays held; release it with `open-conduit work release %s`\n", id, id)
			return nil
		}
		return revised(c, id, func(cx context.Context, w client.Work) error {
			if w.Hold == nil {
				return nil
			}
			_, err := c.ReleaseWork(cx, id, w.Revision, "operator detached", randomKey())
			return err
		})
	}
	cx, cancel := ctx()
	spec, err := c.AttachWork(cx, id, randomKey())
	cancel()
	if err != nil {
		return errors.Join(err, release())
	}
	fmt.Fprintf(notice, "open-conduit: attaching to %s (%s); new events queue until you exit\n", id, spec.Executor)
	// Work that ran in a container attaches in one: this client makes it
	// rather than another process finding the daemon again.
	if containerAttachCommand(spec.Argv) {
		runErr := ContainerAttach(c, id, func(argv []string) error { return run(argv, "") }, notice)
		return errors.Join(runErr, release())
	}
	runErr := run(spec.Argv, spec.Dir)
	return errors.Join(runErr, release())
}

// containerAttachCommand reports whether an attach command is `<binary>
// container attach <work>`.
func containerAttachCommand(argv []string) bool {
	return len(argv) == 4 && argv[1] == "container" && argv[2] == "attach"
}

// ContainerAttach is `open-conduit container attach ID`, for held Work
// whose session ran in a container: the daemon makes an attach container
// (under the binding's current policy, with the Work's home and
// workspace), run starts it attached on the terminal (the docker CLI, in
// the operator's own environment), and the container,
// its gateway and network are removed when it exits. Nothing runs on the
// host but the docker CLI.
func ContainerAttach(c *client.Client, id string, run func(argv []string) error, notice io.Writer) error {
	cx, cancel := ctx()
	a, err := c.ContainerAttach(cx, id, randomKey())
	cancel()
	if err != nil {
		return err
	}
	// An interrupt reaches the container through the terminal; this
	// process stays to remove it.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	runErr := run(a.Argv)
	cx, cancel = ctx()
	defer cancel()
	if err := c.ContainerDetach(cx, id, a.Ref, randomKey()); err != nil {
		fmt.Fprintf(notice, "open-conduit: the attach container %s was not removed: %v\n", a.Ref, err)
		return errors.Join(runErr, err)
	}
	return runErr
}

// ReleasedAhead says what a release of new Work past finish_first passes: n
// started Work that waits for a slot, client.ControlResult.AheadOf.
func ReleasedAhead(n int) string {
	return fmt.Sprintf("it starts ahead of %d started Work waiting for a slot", n)
}

func (o *operator) workControl(sub string, args []string) int {
	switch sub {
	case "hold", "release":
		return o.control(args, workRevision, func(c *client.Client, id, rev, reason, key string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			if sub == "hold" {
				return c.HoldWork(cx, id, rev, reason, key)
			}
			res, err := c.ReleaseWork(cx, id, rev, reason, key)
			if err == nil && res.AheadOf > 0 {
				fmt.Fprintf(o.errOut, "open-conduit: %s\n", ReleasedAhead(res.AheadOf))
			}
			return res, err
		})
	case "rebind":
		f := newFlags("rebind", "revision", "binding", "reason", "key")
		pos, err := f.parse(args)
		if err != nil || len(pos) != 1 || f.get("binding") == "" {
			return usageError(o.errOut, "expected work rebind ID --binding B [--revision N]")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		key := f.key()
		return o.emit(withRevision(c, pos[0], f.get("revision"), workRevision, func(rev string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.RebindWork(cx, pos[0], rev, f.get("binding"), f.get("reason"), key)
		}))
	case "continuity":
		return o.continuity(args)
	case "erase":
		return o.erase(args)
	case "attach":
		f := newFlags("attach")
		keep := f.fs.Bool("keep-held", false, "")
		stream := f.fs.Bool("stream", false, "")
		pos, err := f.parse(args)
		if err != nil || len(pos) != 1 {
			return usageError(o.errOut, "expected work attach ID [--keep-held] [--stream]")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		if *stream || c.Remote() {
			if err := o.streamTerminal(c, pos[0], *keep); err != nil {
				return o.emit(nil, err)
			}
			return 0
		}
		run := o.env.Attach
		if run == nil {
			stdin := o.env.Stdin
			if stdin == nil {
				stdin = os.Stdin
			}
			run = func(argv []string, dir string) error { return RunAttached(argv, dir, stdin, o.out, o.errOut) }
		}
		if err := Attach(c, pos[0], *keep, run, o.errOut); err != nil {
			return o.emit(nil, err)
		}
		return 0
	}
	return -1
}

// continuityTail is how much of each output `work continuity` prints: the
// most the daemon gives.
const continuityTail = 4 << 20

// continuity is `work continuity ID`, which prints what the Work's executor
// keeps for it between attempts, or with --clear discards it.
func (o *operator) continuity(args []string) int {
	f := newFlags("continuity", "revision", "reason", "key")
	clear := f.fs.Bool("clear", false, "")
	asJSON := f.fs.Bool("json", false, "")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 || *clear && *asJSON || !*clear && (f.get("revision") != "" || f.get("reason") != "" || f.get("key") != "") {
		return usageError(o.errOut, "expected work continuity ID [--json], or work continuity ID --clear [--revision N] [--reason TEXT] [--key K]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	if *clear {
		key := f.key()
		return o.emit(withRevision(c, pos[0], f.get("revision"), workRevision, func(rev string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.ClearContinuity(cx, pos[0], rev, f.get("reason"), key)
		}))
	}
	cx, cancel := ctx()
	defer cancel()
	kept, err := c.WorkContinuity(cx, pos[0], continuityTail)
	if err != nil || *asJSON {
		return o.emit(kept, err)
	}
	for _, out := range kept.Outputs {
		if n := int64(len(out.Content)); n < out.Size {
			fmt.Fprintf(o.errOut, "open-conduit: %s: the last %d of %d bytes\n", out.Name, n, out.Size)
		}
		fmt.Fprint(o.out, out.Content)
	}
	return 0
}

// erase is `work erase ID`, which says on stderr what it can't tell in codes:
// whether it is done, and who wasn't asked.
func (o *operator) erase(args []string) int {
	f := newFlags("erase")
	shared := f.fs.Bool("shared", false, "")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected work erase ID [--shared]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	e, err := c.EraseWork(cx, pos[0], *shared)
	if err == nil && e.State != client.ErasureDone {
		held := ""
		if len(e.Waiting) > 0 {
			held = " (held up by " + strings.Join(e.Waiting, ", ") + ")"
		}
		fmt.Fprintf(o.errOut, "open-conduit: %s isn't all erased yet%s; the daemon goes on by itself, and `open-conduit work get %s` says when it is done\n", pos[0], held, pos[0])
	}
	if err == nil && len(e.NotAsked) > 0 {
		fmt.Fprintf(o.errOut, "open-conduit: these extensions don't say they erase what they keep: %s\n", strings.Join(e.NotAsked, ", "))
	}
	return o.emit(e, err)
}

// container is `container attach ID` (the hidden `container run` is the
// binary's own, never reached here).
func (o *operator) container(args []string) int {
	if len(args) == 0 || args[0] != "attach" {
		return usageError(o.errOut, "expected container attach ID [--stream]")
	}
	f := newFlags("container attach")
	stream := f.fs.Bool("stream", false, "")
	pos, err := f.parse(args[1:])
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected container attach ID [--stream]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	if *stream || c.Remote() {
		if err := o.streamTerminal(c, pos[0], false); err != nil {
			return o.emit(nil, err)
		}
		return 0
	}
	run := o.env.Attach
	if run == nil {
		stdin := o.env.Stdin
		if stdin == nil {
			stdin = os.Stdin
		}
		run = func(argv []string, dir string) error { return RunAttached(argv, dir, stdin, o.out, o.errOut) }
	}
	if err := ContainerAttach(c, pos[0], func(argv []string) error { return run(argv, "") }, o.errOut); err != nil {
		return o.emit(nil, err)
	}
	return 0
}

// reconcileScope requests an immediate reconcile; without --revision the
// scope's current revision is used.
func (o *operator) reconcileScope(args []string) int {
	f := newFlags("reconcile", "revision", "key")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected scopes reconcile ID [--revision N]")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	rev := f.get("revision")
	if rev == "" {
		s, err := c.Scope(cx, pos[0])
		if err != nil {
			return o.emit(nil, err)
		}
		rev = s.Revision
	}
	return o.emit(c.ReconcileScope(cx, pos[0], rev, f.key()))
}

// claimRef is the claim syntax: [scope#]ITEM, also #ITEM. What an item is
// called (12, ENG-12, acme/tracker#12) is the extension's to say, not this
// command's. An item may have a # of its own after a path, which no scope's ID
// can be.
var claimRef = regexp.MustCompile(`^(?:([a-z][a-z0-9_-]{0,62})?#)?((?:[^\s#/]+/[^\s#]+#)?[^\s#]{1,200})$`)

// ParseClaim splits "scope#12", "#12", "12", "scope#ENG-12", "ENG-12",
// "acme/tracker#12" or "scope#acme/tracker#12".
func ParseClaim(s string) (scope, item string, ok bool) {
	m := claimRef.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// ClaimAction is the scope action extensions offer for claiming an item
// by hand.
const ClaimAction = "claim"

// providedBy reports whether provider names a's provider, by its full name
// or its last path segment; an empty one names any.
func providedBy(a client.Action, provider string) bool {
	return provider == "" || a.Provider == provider || strings.HasSuffix(a.Provider, "/"+provider)
}

// taking are the actions that input may be for, by the patterns they give.
func taking(actions []client.Action, input string) []client.Action {
	return slices.DeleteFunc(slices.Clone(actions), func(a client.Action) bool { return !extension.TakesInput(a.Pattern, input) })
}

// InvokeNamed invokes action id on t through the provider named provider
// (its full name or its last path segment) or, when provider is empty, the
// only one that offers the action, or the only one of several that takes such
// an input. The extension authorises the call and writes the Event; this only
// addresses it.
func InvokeNamed(cx context.Context, c *client.Client, t client.ActionTarget, provider, id, input, key string) (client.ActionResult, error) {
	actions, err := c.Actions(cx, t)
	if err != nil {
		return client.ActionResult{}, err
	}
	var found []client.Action
	for _, a := range actions {
		if a.ID == id && providedBy(a, provider) {
			found = append(found, a)
		}
	}
	where := "scope " + t.ScopeID
	if t.WorkID != "" {
		where = "Work " + t.WorkID
	}
	if takes := taking(found, input); len(takes) > 0 {
		found = takes
	}
	switch len(found) {
	case 0:
		return client.ActionResult{}, fmt.Errorf("%s offers no %s action%s", where, id, map[bool]string{true: "", false: " from " + provider}[provider == ""])
	case 1:
		return c.InvokeAction(cx, t, found[0].Provider, id, input, key)
	}
	var offers []string
	for _, a := range found {
		offers = append(offers, a.Provider+": "+a.Prompt)
	}
	return client.ActionResult{}, fmt.Errorf("%s has several %s actions (%s); pass --entry with one of their providers", where, id, strings.Join(offers, ", "))
}

// onlyClaimScope is the scope a claim of item means when the operator names
// none: the only enabled scope they may operate that offers a claim, through
// provider when one is named, or the only one of several whose claim takes such
// an item. Otherwise the item could be any one's, so the error names them and
// nothing is claimed.
func onlyClaimScope(cx context.Context, c *client.Client, provider, item string) (string, error) {
	var offer, takes, prompts []string
	q := url.Values{"limit": {"200"}, "enabled": {"true"}, "may": {"operate"}}
	for {
		page, err := c.Scopes(cx, q)
		if err != nil {
			return "", err
		}
		for _, sc := range page.Items {
			actions, err := c.Actions(cx, client.ActionTarget{ScopeID: sc.ID})
			if err != nil {
				return "", err
			}
			claims := slices.DeleteFunc(actions, func(a client.Action) bool { return a.ID != ClaimAction || !providedBy(a, provider) })
			if len(claims) == 0 {
				continue
			}
			offer = append(offer, sc.ID)
			for _, a := range claims {
				prompts = append(prompts, sc.ID+": "+a.Prompt)
			}
			if len(taking(claims, item)) > 0 {
				takes = append(takes, sc.ID)
			}
		}
		if page.NextCursor == "" {
			break
		}
		q.Set("cursor", page.NextCursor)
	}
	switch {
	case len(offer) == 0:
		return "", fmt.Errorf("no enabled scope you may operate offers a claim%s", map[bool]string{true: "", false: " from " + provider}[provider == ""])
	case len(offer) == 1:
		return offer[0], nil // whose extension says why, if it doesn't take the item
	case len(takes) == 0:
		return "", fmt.Errorf("no scope's claim takes %s (%s)", item, strings.Join(prompts, ", "))
	case len(takes) == 1:
		return takes[0], nil
	}
	return "", fmt.Errorf("several scopes offer a claim of %s (%s); say which, for example open-conduit claim %s#%s", item, strings.Join(takes, ", "), takes[0], item)
}

func (o *operator) claim(args []string) int {
	f := newFlags("claim", "scope", "entry", "key")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, "expected claim [SCOPE#]ITEM [--scope S] [--entry NAME]")
	}
	scope, item, ok := ParseClaim(pos[0])
	if !ok {
		return usageError(o.errOut, "expected an issue or PR, such as 12, #12, ENG-12, SCOPE#12 or OWNER/REPO#12")
	}
	if scope == "" {
		scope = f.get("scope")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	if scope == "" {
		if scope, err = onlyClaimScope(cx, c, f.get("entry"), item); err != nil {
			return o.emit(nil, err)
		}
	}
	return o.emit(InvokeNamed(cx, c, client.ActionTarget{ScopeID: scope}, f.get("entry"), ClaimAction, item, f.key()))
}

// actions lists or invokes the actions extensions offer on a scope or Work.
func (o *operator) actions(args []string) int {
	usage := "expected actions list (--scope S | --work W) | actions run PROVIDER ID (--scope S | --work W) [--input TEXT] [--opening TEXT] [--key K]"
	if len(args) == 0 || args[0] != "list" && args[0] != "run" {
		return usageError(o.errOut, usage)
	}
	f := newFlags("actions", "scope", "work", "input", "opening", "key")
	asJSON := f.fs.Bool("json", false, "")
	pos, err := f.parse(args[1:])
	t := client.ActionTarget{ScopeID: f.get("scope"), WorkID: f.get("work")}
	if err != nil || (t.ScopeID == "") == (t.WorkID == "") || args[0] == "list" && len(pos) != 0 || args[0] == "run" && len(pos) != 2 {
		return usageError(o.errOut, usage)
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	cx, cancel := ctx()
	defer cancel()
	if args[0] == "list" {
		actions, err := c.Actions(cx, t)
		if err != nil || *asJSON {
			return o.emit(actions, err)
		}
		return o.table(actions, actionColumns)
	}
	return o.emit(c.InvokeActionOpening(cx, t, pos[0], pos[1], f.get("input"), f.get("opening"), f.key()))
}
