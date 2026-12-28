package management

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// Sign-ins (GET, POST and DELETE /sign-ins): a person signs in to an outside
// service in their browser, for an extension to act with
// (extension.SignInProvider). Whoever calls sends the browser to the page the
// first call answers and hands back what it returned with, so a web
// application does it from an address of its own as the CLI does from a
// loopback one. A sign-in is known by the stored secret it is kept under.

// SignIns runs the extensions' sign-ins. A refusal the extension made is an
// extension.OperationError, and what nobody offers or keeps
// storage.ErrNotFound.
type SignIns interface {
	// Start begins one of the kind named in full ("mcp.server"). refs are
	// secrets by reference.
	Start(ctx context.Context, kind string, s extension.SignInStart, refs map[string]string) (extension.SignInPage, error)
	Complete(ctx context.Context, r extension.SignInReturn) (extension.SignIn, error)
	List(ctx context.Context) ([]extension.SignIn, error)
	Forget(ctx context.Context, name string) error
}

type wireSignInRequest struct {
	Kind        string            `json:"kind" api:"required" doc:"The kind of sign-in: its extension's name, a dot and its own, such as mcp.server."`
	Args        map[string]string `json:"args,omitempty" doc:"The kind's arguments, by name."`
	Secrets     map[string]string `json:"secrets,omitempty" doc:"Secrets the arguments name: a name to a reference such as stored:crm_client. Never a value."`
	RedirectURI string            `json:"redirect_uri" api:"required" doc:"Where the service sends the browser back to: https, or http to a loopback address, with no query."`
}

type wireSignInPage struct {
	Name      string    `json:"name"`
	URL       string    `json:"url" doc:"The page to send the person's browser to."`
	State     string    `json:"state" doc:"What the state parameter holds when the browser comes back. Complete the sign-in only for whoever started the one with this state."`
	ExpiresAt time.Time `json:"expires_at" doc:"When it has to be started again."`
}

type wireSignInReturn struct {
	Query string `json:"query" api:"required" doc:"The query string the browser came back with, as it was."`
}

type wireSignIn struct {
	Name       string     `json:"name" doc:"The stored secret it is kept under."`
	Kind       string     `json:"kind"`
	Service    string     `json:"service" doc:"What it is a sign-in to, such as a server's URL."`
	State      string     `json:"state" doc:"pending (started, never completed), signed_in or ended (somebody has to sign in again)."`
	Reason     string     `json:"reason,omitempty" doc:"Why an ended one ended."`
	SignedInAt *time.Time `json:"signed_in_at,omitempty"`
	SignedInBy string     `json:"signed_in_by,omitempty" doc:"Who signed in, as KIND:ID."`
	Reference  string     `json:"reference" doc:"What a config's secret_refs reads it with."`
	// UsedBy is what reads it in the active config.
	UsedBy []wireSecretUse `json:"used_by"`
}

type wireSignIns struct {
	SignIns []wireSignIn `json:"sign_ins"`
}

type wireForgottenSignIn struct {
	Name      string `json:"name"`
	Forgotten bool   `json:"forgotten"`
}

func (s *Server) signIns() (SignIns, error) {
	if s.o.SignIns == nil {
		return nil, fail(503, "sign_ins_unavailable", "this daemon has no secret store to keep a sign-in in")
	}
	return s.o.SignIns, nil
}

// signInError is the answer for a sign-in that failed. What the extension
// says is the service's answer, not a fault in the request, so it is a 502
// with the extension's own code, but for an argument to change.
func signInError(err error) error {
	var refused *extension.OperationError
	switch {
	case errors.As(err, &refused):
		out := mapError(err)
		if out.code != extension.ProbeInvalidInput && out.code != "secret_unavailable" {
			out.status = http.StatusBadGateway
		}
		return out
	case errors.Is(err, extension.ErrSecretTaken):
		return fail(409, "secret_exists", "a stored secret already has this name; choose another")
	case errors.Is(err, context.DeadlineExceeded):
		return fail(503, "unavailable", "the extension didn't answer in time; retry")
	}
	return err
}

func (s *Server) startSignIn(c *call, in *wireSignInRequest) (int, *wireSignInPage, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	c.note("kind", truncate(in.Kind, 100))
	signIns, err := s.signIns()
	if err != nil {
		return 0, nil, err
	}
	name := c.params[0]
	if !config.ValidSecretName(name) {
		return 0, nil, secretStoreError(config.ErrSecretName)
	}
	if err := extension.CheckSignInRedirect(in.RedirectURI); err != nil {
		return 0, nil, fail(422, "invalid_redirect", err.Error())
	}
	if err := checkSecretRefs(in.Secrets); err != nil {
		return 0, nil, err
	}
	p, err := signIns.Start(c.ctx, in.Kind, extension.SignInStart{Name: name, Args: in.Args, Redirect: in.RedirectURI, Caller: c.who.acting().caller()}, in.Secrets)
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil, fail(404, "not_found", "no installed extension offers a sign-in of that kind")
	}
	if err != nil {
		return 0, nil, signInError(err)
	}
	return 200, &wireSignInPage{Name: name, URL: p.URL, State: p.State, ExpiresAt: p.Expires.UTC()}, nil
}

func (s *Server) completeSignIn(c *call, in *wireSignInReturn) (int, *wireSignIn, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	signIns, err := s.signIns()
	if err != nil {
		return 0, nil, err
	}
	if in.Query == "" || len(in.Query) > extension.MaxSignInQuery {
		return 0, nil, fail(422, "invalid_query", "query is the query string the browser came back with")
	}
	done, err := signIns.Complete(c.ctx, extension.SignInReturn{Name: c.params[0], Query: in.Query})
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil, noSignIn()
	}
	if err != nil {
		return 0, nil, signInError(err)
	}
	s.secretChanged()
	out := s.wireSignIn(done, s.secretUsesOf())
	return 200, &out, nil
}

func (s *Server) listSignIns(c *call) (int, *wireSignIns, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	signIns, err := s.signIns()
	if err != nil {
		return 0, nil, err
	}
	list, err := signIns.List(c.ctx)
	if err != nil {
		return 0, nil, signInError(err)
	}
	uses := s.secretUsesOf()
	out := &wireSignIns{SignIns: []wireSignIn{}}
	for _, x := range list {
		out.SignIns = append(out.SignIns, s.wireSignIn(x, uses))
	}
	sort.Slice(out.SignIns, func(i, j int) bool { return out.SignIns[i].Name < out.SignIns[j].Name })
	return 200, out, nil
}

// forgetSignIn is refused while the active config reads the sign-in, as
// removing any stored secret is. Taking the entry that used one
// out of the config leaves it, for the next entry or for a person to forget.
// Revoking waits on the service, so the config isn't held for it: one applied
// in between finds the sign-in gone, as if it had been revoked there.
func (s *Server) forgetSignIn(c *call, in *noBody) (int, *wireForgottenSignIn, error) {
	if len(c.body) > 0 {
		if err := c.decode(); err != nil {
			return 0, nil, err
		}
	}
	signIns, err := s.signIns()
	if err != nil {
		return 0, nil, err
	}
	name := c.params[0]
	err = s.o.Config.Holding(func(snapshot *config.Snapshot) error {
		var using []config.Diagnostic
		for _, p := range secretReferences(snapshot)[config.StoredScheme+":"+name] {
			using = append(using, config.Diagnostic{Path: p, Code: "secret_in_use", Message: "the active config reads " + config.StoredScheme + ":" + name + " here"})
		}
		if len(using) > 0 {
			return &apiError{status: 409, code: "secret_in_use", message: "the active config refers to this sign-in; apply a config without those references first", details: using}
		}
		return nil
	})
	if err == nil {
		err = signIns.Forget(c.ctx, name)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return 0, nil, noSignIn()
	}
	if err != nil {
		return 0, nil, signInError(err)
	}
	return 200, &wireForgottenSignIn{Name: name, Forgotten: true}, nil
}

func noSignIn() *apiError {
	return fail(404, "not_found", "no extension keeps a sign-in of that name")
}

// secretUsesOf finds what reads a stored name in the active config.
func (s *Server) secretUsesOf() func(name string) []wireSecretUse {
	snapshot, _ := s.o.Config.Current()
	refs := secretReferences(snapshot)
	return func(name string) []wireSecretUse {
		return secretUses(snapshot, refs[config.StoredScheme+":"+name])
	}
}

func (s *Server) wireSignIn(x extension.SignIn, uses func(string) []wireSecretUse) wireSignIn {
	out := wireSignIn{Name: x.Name, Kind: x.Kind, Service: x.Service, State: x.State, Reason: x.Reason, SignedInBy: x.By.String(),
		Reference: config.StoredScheme + ":" + x.Name, UsedBy: uses(x.Name)}
	if !x.At.IsZero() {
		at := x.At.UTC()
		out.SignedInAt = &at
	}
	return out
}

// checkSecretRefs refuses secrets that aren't names to references. A reference
// may be a value somebody pasted, so it is never repeated.
func checkSecretRefs(refs map[string]string) error {
	if len(refs) > maxProbeSecrets {
		return fail(400, "malformed", "too many secrets")
	}
	for name, ref := range refs {
		if !config.ValidSecretName(name) || !config.ValidSecretRef(ref) {
			return fail(422, "not_a_reference", "secrets maps a secret's name to a reference such as stored:NAME, never to its value")
		}
	}
	return nil
}
