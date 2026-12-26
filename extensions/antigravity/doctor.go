package antigravity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/protocol"
)

// InstalledCheckName is doctor's antigravity: whether the CLI each binding
// runs on this host is there and, for one that signs in with a Google
// account, signed in. AuthCheckName is antigravity-auth: with secrets
// checked, whether each binding's Gemini API key works.
const (
	InstalledCheckName = "antigravity"
	AuthCheckName      = "antigravity-auth"
)

// The codes doctor reports. They name no value and carry no provider text.
const (
	codeInstalled    = "installed"
	codeMissing      = "agy_missing"
	codeSignedOut    = "signed_out"
	codeUnseen       = "sign_in_not_seen"
	credOK           = "ok"
	credUnauthorised = "unauthorised"
	credUnreachable  = "unreachable"
	credNone         = "not_configured"
	credNotChecked   = "not_checked"
	credUnresolved   = "secret_unresolved"
	credUnexpected   = "unexpected_status"
	credRateLimited  = "rate_limited"
)

var codeStatus = map[string]string{
	codeInstalled: "ok", credOK: "ok", credNotChecked: "info",
	codeUnseen: "warn", credUnreachable: "warn", credUnexpected: "warn", credRateLimited: "warn",
	codeMissing: "fail", codeSignedOut: "fail", credUnauthorised: "fail", credNone: "fail", credUnresolved: "fail",
}

var statusRank = map[string]int{"ok": 0, "info": 1, "warn": 2, "fail": 3}

// worst is the code of the most serious of codes, "" for none.
func worst(codes []string) string {
	out := ""
	for _, code := range codes {
		if out == "" || statusRank[codeStatus[code]] > statusRank[codeStatus[out]] {
			out = code
		}
	}
	return out
}

// CLI is how the antigravity check asks the CLI; a zero one runs it.
type CLI struct {
	// Version is `<binary> --version`.
	Version func(ctx context.Context, binary string) (string, error)
	// Status is `<binary> login --status` with env over this process's own:
	// nil when signed in, ErrSignedOut when not, and any other error when the
	// CLI couldn't say.
	Status func(ctx context.Context, binary string, env map[string]string) error
	// GOOS is the platform (runtime.GOOS when empty).
	GOOS string
}

// busVar is how a run on Linux reaches the desktop's keyring, where the CLI
// may keep its sign-in.
const busVar = "DBUS_SESSION_BUS_ADDRESS"

// ErrSignedOut is a CLI that says it has no sign-in.
var ErrSignedOut = errors.New("not signed in")

const signIn = "run agy login as the user the daemon runs as, or give the binding a Gemini API key (a selected secret, mapped to " + apiKeyVar + " in secret_env)"

// CheckInstalled is the antigravity check: `<binary> --version` for each
// binary the antigravity bindings run on this host, and `<binary> login
// --status` for each home one signs in from with a Google account. It starts
// no session and spends nothing, so doctor runs it with no daemon too. A
// binding with an API key is left to antigravity-auth, which has the key. One
// in a container never runs the host's CLI, so it is never looked for here:
// its container provider runs VersionProbe in the binding's image, or, when
// the provider runs no probe, it is named as not checked.
func CheckInstalled(ctx context.Context, cfg protocol.CheckConfig, cli CLI) protocol.CheckRunResult {
	if cli.Version == nil {
		cli.Version = binaryVersion
	}
	if cli.Status == nil {
		cli.Status = loginStatus
	}
	if cli.GOOS == "" {
		cli.GOOS = runtime.GOOS
	}
	type target struct {
		binary, home string
		bindings     []string
		env          map[string]string
		// bus says the runs are given the desktop's session bus.
		bus bool
	}
	var binaries, logins []*target
	add := func(list *[]*target, t target, name string) {
		for _, have := range *list {
			if have.binary == t.binary && have.home == t.home && have.bus == t.bus {
				have.bindings = append(have.bindings, name)
				return
			}
		}
		t.bindings = []string{name}
		*list = append(*list, &t)
	}
	var contained, unchecked, boxed []string
	for _, scope := range cfg.Scopes {
		for _, b := range scope.Bindings {
			if b.Executor != Name {
				continue
			}
			c, err := ParseConfig(b.Config)
			if err != nil {
				continue
			}
			name := scope.ID + "/" + b.Name
			switch {
			case b.Probed:
				contained = append(contained, name)
				continue
			case b.Isolation == protocol.IsolationContainer:
				unchecked = append(unchecked, name)
				continue
			}
			add(&binaries, target{binary: c.Binary}, name)
			switch {
			case !c.signsIn(b):
			case b.Isolation == protocol.IsolationSandbox:
				// A sandbox hides the login keychain, so what the CLI says out
				// here isn't what it will say in there.
				boxed = append(boxed, name)
			default:
				add(&logins, target{binary: c.Binary, home: c.Env["HOME"], env: c.Env, bus: slices.Contains(b.PassEnv, busVar)}, name)
			}
		}
	}
	res := protocol.CheckRunResult{OK: true, Status: "ok", Code: codeInstalled}
	if len(binaries) == 0 {
		res.Status, res.Code, res.Detail = "info", credNone, "no antigravity bindings"
		if len(contained)+len(unchecked) > 0 {
			res.Code, res.Detail = "in_container", "every antigravity binding runs agy in its container, not on this host, so this host needs no agy"
		}
	}
	// Each answer is asked for at once, so a CLI that hangs costs one budget.
	codes, items := make([]string, len(binaries)+len(logins)), make([]string, len(binaries)+len(logins))
	missing := make([]bool, len(binaries))
	var wg sync.WaitGroup
	for i, t := range binaries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := cli.Version(ctx, t.binary)
			if err != nil {
				missing[i], codes[i] = true, codeMissing
				items[i] = fmt.Sprintf("%s (bindings %s): not runnable; install the Antigravity CLI, or set the binding's binary to its path, then run open-conduit service install again if the daemon runs as the service", filepath.Base(t.binary), strings.Join(t.bindings, ", "))
				return
			}
			codes[i], items[i] = codeInstalled, filepath.Base(t.binary)+": "+v
		}()
	}
	wg.Wait()
	for i, t := range logins {
		n := len(binaries) + i
		if gone := func() bool {
			for j, b := range binaries {
				if b.binary == t.binary {
					return missing[j]
				}
			}
			return false
		}(); gone {
			continue // Said already, and there is nothing to ask.
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			who := "sign-in"
			if t.home != "" {
				who += " in " + t.home
			}
			bindings := strings.Join(t.bindings, ", ")
			switch err := cli.Status(ctx, t.binary, t.env); {
			case err == nil:
				codes[n], items[n] = codeInstalled, who+": signed in"
			case !errors.Is(err, ErrSignedOut):
				codes[n], items[n] = codeUnseen, fmt.Sprintf("%s (bindings %s): the Antigravity CLI couldn't say whether it is signed in; run agy login --status to see why", who, bindings)
			case cli.GOOS == "linux" && t.bus:
				codes[n], items[n] = credNotChecked, fmt.Sprintf("%s (bindings %s): no sign-in that doctor can see, which it can't if it is in the desktop's keyring; run agy login --status to see", who, bindings)
			case cli.GOOS == "linux":
				// The keyring is reached over the session bus, whose address
				// isn't in a package's environment.
				codes[n], items[n] = codeUnseen, fmt.Sprintf("%s (bindings %s): no sign-in that doctor can see. One in the desktop's keyring can't be seen from here: if agy login --status finds it, add %s to the binding's pass_env so its runs can. Otherwise %s", who, bindings, busVar, signIn)
			default:
				codes[n], items[n] = codeSignedOut, fmt.Sprintf("%s (bindings %s): not signed in; %s", who, bindings, signIn)
			}
		}()
	}
	wg.Wait()
	for i, item := range items {
		if item != "" {
			res.Items = append(res.Items, item)
			if statusRank[codeStatus[codes[i]]] > statusRank[res.Status] {
				res.Status, res.Code = codeStatus[codes[i]], codes[i]
			}
		}
	}
	if len(boxed) > 0 {
		res.Items = append(res.Items, "sign-in (bindings "+strings.Join(boxed, ", ")+"): a sandboxed run can't reach the daemon's own sign-in; give the binding a Gemini API key (a selected secret, mapped to "+apiKeyVar+" in secret_env)")
		if statusRank[codeStatus[codeUnseen]] > statusRank[res.Status] {
			res.Status, res.Code = codeStatus[codeUnseen], codeUnseen
		}
	}
	res.OK = res.Status != "fail"
	if len(contained) > 0 {
		res.Items = append(res.Items, "in their container images, not on the host: "+strings.Join(contained, ", "))
	}
	if len(unchecked) > 0 {
		res.Items = append(res.Items, "not checked: in containers whose provider tests no version, not on the host: "+strings.Join(unchecked, ", "))
	}
	return res
}

// signsIn reports whether a host binding's runs use the Google sign-in of
// their home, as far as its config says: it gives them neither a key nor
// Google Cloud's credentials.
func (c Config) signsIn(b protocol.CheckBinding) bool {
	if c.Env[apiKeyVar] != "" || c.Env[adcVar] != "" || slices.Contains(b.PassEnv, apiKeyVar) || slices.Contains(b.PassEnv, adcVar) {
		return false
	}
	for _, secret := range b.SecretNames {
		if c.secretVariable(secret) == apiKeyVar {
			return false
		}
	}
	return true
}

// binaryVersion runs `<binary> --version`.
func binaryVersion(ctx context.Context, binary string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "--version").Output()
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(out))
	if len(v) > 120 {
		v = v[:120]
	}
	return v, nil
}

// loginStatus runs `<binary> login --status`.
func loginStatus(ctx context.Context, binary string, env map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "login", "--status")
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil && (strings.Contains(string(out), "not signed in") || strings.Contains(string(out), "is not set")) {
		return ErrSignedOut
	}
	return err
}

// AuthOptions are what the key check reaches; zero values are Google's API
// and an ordinary client.
type AuthOptions struct {
	// Budget bounds each binding's probe (default 8s); bindings are tried
	// at once.
	Budget    time.Duration
	GeminiURL string
	HTTP      *http.Client
	// Secrets resolves the secrets a binding selects (sdk.Host's
	// BindingSecrets).
	Secrets func(ctx context.Context, scope domain.ID, binding string, names []string) (map[string]string, error)
}

// CheckAuth is antigravity-auth, run only when doctor checks secrets: for
// each antigravity binding with a Gemini API key, one free authenticated
// request (listing the endpoint's models) with the key its runs would be
// given, to the endpoint they would reach. A binding that signs in with a
// Google account is left to the antigravity check.
func CheckAuth(ctx context.Context, cfg protocol.CheckConfig, o AuthOptions) protocol.CheckRunResult {
	type binding struct {
		scope domain.ID
		b     protocol.CheckBinding
		c     Config
	}
	var bindings []binding
	for _, scope := range cfg.Scopes {
		for _, b := range scope.Bindings {
			if b.Executor != Name {
				continue
			}
			if c, err := ParseConfig(b.Config); err == nil {
				bindings = append(bindings, binding{domain.ID(scope.ID), b, c})
			}
		}
	}
	if len(bindings) == 0 {
		return protocol.CheckRunResult{OK: true, Status: "info", Code: credNone, Detail: "no antigravity bindings"}
	}
	budget := o.Budget
	if budget <= 0 {
		budget = probeBudget
	}
	// Every binding is tried at once, each within its own budget, so one
	// endpoint that never answers costs one budget and not the host's whole
	// deadline for check.run (20s). Items keep the config's order.
	codes, items := make([]string, len(bindings)), make([]string, len(bindings))
	var wg sync.WaitGroup
	for i, j := range bindings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			code, detail := credential(cx, j.scope, j.b, j.c, o)
			codes[i], items[i] = code, fmt.Sprintf("%s/%s: %s (%s)", j.scope, j.b.Name, code, detail)
		}()
	}
	wg.Wait()
	code := worst(codes)
	return protocol.CheckRunResult{OK: codeStatus[code] != "fail", Status: codeStatus[code], Code: code, Items: items}
}

// credential checks one binding's credential: its code and what was
// checked against where (never a value).
func credential(ctx context.Context, scope domain.ID, b protocol.CheckBinding, c Config, o AuthOptions) (string, string) {
	secrets := map[string]string{}
	if len(b.SecretNames) > 0 {
		if o.Secrets == nil {
			return credNotChecked, "the host can't resolve the binding's secrets"
		}
		v, err := o.Secrets(ctx, scope, b.Name, b.SecretNames)
		if err != nil {
			return credUnresolved, "a selected secret didn't resolve"
		}
		secrets = v
	}
	vars := map[string]string{}
	if err := c.bindingVars(vars, secrets); err != nil {
		return credNone, "a selected secret maps to a reserved variable"
	}
	if key := vars[apiKeyVar]; key != "" {
		base := strings.TrimRight(vars[baseURLVar], "/")
		if base == "" {
			base = o.GeminiURL
		}
		if base == "" {
			base = geminiAPI
		}
		return probe(ctx, o.HTTP, base+"/v1beta/models", key)
	}
	if slices.Contains(b.PassEnv, apiKeyVar) && vars[adcVar] == "" {
		return credNotChecked, "its key is the daemon's own " + apiKeyVar + ", which pass_env gives its runs and not this check"
	}
	hint := ""
	if vars["GOOGLE_API_KEY"] != "" {
		hint = "; the Antigravity CLI doesn't read GOOGLE_API_KEY, so map the key to " + apiKeyVar
	}
	switch {
	case vars[adcVar] != "" || slices.Contains(b.PassEnv, adcVar):
		return credNotChecked, "signs in with Google Cloud's application default credentials, which have no free check"
	case b.Isolation == protocol.IsolationContainer:
		return credNone, "no credential: a container binding signs in with a selected secret, mapped to " + apiKeyVar + hint
	case b.Isolation == protocol.IsolationSandbox:
		return credNotChecked, "a sandboxed binding signs in with a selected secret, mapped to " + apiKeyVar + ", never the daemon's own sign-in; this one selects none" + hint
	}
	return credNotChecked, "signs in with a Google account, which the " + InstalledCheckName + " check looks for" + hint
}

// probe lists the endpoint's models with key and classifies the answer by
// status alone: the provider's own text is never read. The Gemini API refuses
// a key it doesn't know with a 400, and the request has nothing else in it to
// refuse.
func probe(ctx context.Context, client *http.Client, target, key string) (string, string) {
	host := "the configured endpoint"
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		host = u.Host
	}
	detail := host + ", " + apiKeyVar
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return credUnreachable, detail
	}
	req.Header.Set("X-Goog-Api-Key", key)
	req.Header.Set("User-Agent", "open-conduit")
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return credUnreachable, detail
	}
	_ = resp.Body.Close()
	switch s := resp.StatusCode; {
	case s >= 200 && s < 300:
		return credOK, detail
	case s == http.StatusBadRequest || s == http.StatusUnauthorized || s == http.StatusForbidden:
		return credUnauthorised, detail
	case s == http.StatusTooManyRequests:
		return credRateLimited, detail
	default:
		return credUnexpected, fmt.Sprintf("%s, HTTP %d", detail, s)
	}
}

// probeBudget bounds one probe, well inside the host's deadline for the
// whole check.
const probeBudget = 8 * time.Second
