package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/storage"
)

// signInTimeout bounds each half of a sign-in, which asks the outside service
// several things in turn.
const signInTimeout = 45 * time.Second

// SignIns are the package's sign-ins (manifest sign_ins), or nil when it
// offers none. Its refusals are extension.OperationErrors.
func (r *Remote) SignIns() extension.SignInProvider {
	if len(r.m.Provides.SignIns) == 0 {
		return nil
	}
	return remoteSignIns{r}
}

type remoteSignIns struct{ r *Remote }

var errSignIn = &extension.OperationError{Code: "sign_in_invalid", Message: "the extension answered with a sign-in the host can't use"}

func (v remoteSignIns) SignInKinds() []extension.SignInKind {
	var out []extension.SignInKind
	for _, d := range v.r.m.Provides.SignIns {
		k := extension.SignInKind{Name: d.Name, Summary: d.Summary}
		for _, a := range d.Args {
			k.Args = append(k.Args, extension.ProbeArg{Name: a.Name, Summary: a.Summary, Required: a.Required})
		}
		out = append(out, k)
	}
	return out
}

func (v remoteSignIns) StartSignIn(ctx context.Context, s extension.SignInStart) (extension.SignInPage, error) {
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	var out protocol.SignInStartResult
	if err := v.r.p.Call(ctx, "signin.start", protocol.SignInStartParams{Kind: s.Kind, Name: s.Name, Args: s.Args, Secrets: s.Secrets, Redirect: s.Redirect,
		Caller: protocol.Caller{Kind: s.Caller.Kind, ID: s.Caller.ID}}, &out); err != nil {
		return extension.SignInPage{}, err
	}
	p := extension.SignInPage{URL: out.URL, State: out.State, Expires: out.ExpiresAt}
	if p.Validate() != nil {
		return extension.SignInPage{}, errSignIn
	}
	return p, nil
}

func (v remoteSignIns) CompleteSignIn(ctx context.Context, r extension.SignInReturn) (extension.SignIn, error) {
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	var out protocol.SignIn
	if err := v.r.p.Call(ctx, "signin.complete", protocol.SignInCompleteParams{Name: r.Name, Query: r.Query}, &out); err != nil {
		return extension.SignIn{}, err
	}
	s := out.Extension()
	if s.Validate() != nil || s.Name != r.Name || !v.offers(s.Kind) {
		return extension.SignIn{}, errSignIn
	}
	return s, nil
}

func (v remoteSignIns) SignIns(ctx context.Context) ([]extension.SignIn, error) {
	ctx, cancel := context.WithTimeout(ctx, choicesTimeout)
	defer cancel()
	var out protocol.SignInListResult
	if err := v.r.p.Call(ctx, "signin.list", struct{}{}, &out); err != nil {
		return nil, err
	}
	var list []extension.SignIn
	for _, w := range out.SignIns {
		s := w.Extension()
		if s.Validate() != nil || !v.offers(s.Kind) {
			return nil, errSignIn
		}
		list = append(list, s)
	}
	return list, nil
}

func (v remoteSignIns) ForgetSignIn(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	return v.r.p.Call(ctx, "signin.forget", protocol.SignInForgetParams{Name: name}, nil)
}

func (v remoteSignIns) offers(kind string) bool {
	return slices.ContainsFunc(v.r.m.Provides.SignIns, func(d protocol.SignInDecl) bool { return d.Name == kind })
}

// keptSecret serves secret.keep, secret.kept and secret.drop. The host's
// store holds each to the extension that keeps it.
func (s *Service) keptSecret(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if s.deps.Kept == nil {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "kept secrets")
	}
	if method == "secret.keep" {
		var p protocol.SecretKeepParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		err := s.deps.Kept.KeepSecret(ctx, p.Name, p.Value)
		if errors.Is(err, extension.ErrSecretTaken) {
			return nil, protocol.Errorf(protocol.CodeConflict, extension.ErrSecretTaken.Error())
		}
		return struct{}{}, err
	}
	var p protocol.SecretKeptParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	if method == "secret.drop" {
		return struct{}{}, s.deps.Kept.DropSecret(ctx, p.Name)
	}
	value, err := s.deps.Kept.KeptSecret(ctx, p.Name)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, protocol.Errorf(protocol.CodeNotFound, "the extension keeps no secret of that name")
	}
	if err != nil {
		return nil, err
	}
	return protocol.SecretKeptResult{Value: value}, nil
}
