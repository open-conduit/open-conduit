package sdk

import (
	"context"
	"encoding/json"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// signIn serves signin.start, signin.complete, signin.list and signin.forget.
func (s *Server) signIn(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	e := s.ext
	if e.StartSignIn == nil || e.CompleteSignIn == nil || e.SignIns == nil || e.ForgetSignIn == nil {
		return nil, notFound(method)
	}
	switch method {
	case "signin.start":
		var p protocol.SignInStartParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		page, err := e.StartSignIn(ctx, s.host, extension.SignInStart{Kind: p.Kind, Name: p.Name, Args: p.Args, Secrets: p.Secrets, Redirect: p.Redirect,
			Caller: extension.Caller{Kind: p.Caller.Kind, ID: p.Caller.ID}})
		if err != nil {
			return nil, err
		}
		return protocol.SignInStartResult{URL: page.URL, State: page.State, ExpiresAt: page.Expires.UTC()}, nil
	case "signin.complete":
		var p protocol.SignInCompleteParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		done, err := e.CompleteSignIn(ctx, s.host, extension.SignInReturn{Name: p.Name, Query: p.Query})
		if err != nil {
			return nil, err
		}
		return protocol.FromSignIn(done), nil
	case "signin.list":
		list, err := e.SignIns(ctx, s.host)
		if err != nil {
			return nil, err
		}
		out := protocol.SignInListResult{SignIns: []protocol.SignIn{}}
		for _, x := range list {
			out.SignIns = append(out.SignIns, protocol.FromSignIn(x))
		}
		return out, nil
	}
	var p protocol.SignInForgetParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	return struct{}{}, e.ForgetSignIn(ctx, s.host, p.Name)
}
