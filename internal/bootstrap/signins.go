package bootstrap

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// secretStore is the daemon's one secret store: every write of the secrets
// file goes through its lock.
func (d *daemon) secretStore() *config.SecretStore {
	d.secretsOnce.Do(func() {
		d.secrets = &config.SecretStore{File: d.resolver.SecretsFile, Providers: d.secretProvider, Policy: d.resolver.Policy, Cache: d.resolver.Cache,
			Owner: func(ctx context.Context) (string, error) { return management.SecretStoreOwner(ctx, d.coord, d.now) }}
	})
	return d.secrets
}

// secretKeeper is that store as extensions keep secrets of their own in it.
func (d *daemon) secretKeeper() management.SecretKeeper {
	return management.SecretKeeper{Store: d.coord, Secrets: d.secretStore(), Resolver: d.resolver, Now: d.now,
		Settings: func() config.SecretStoreSettings {
			if s, _ := d.extensionSnapshot(); s != nil {
				return s.Settings.SecretStore
			}
			return config.SecretStoreSettings{}
		}}
}

// keptNames is the package that keeps each name.
func (d *daemon) keptNames(ctx context.Context) (map[string]string, error) {
	return management.SecretKeeper{Store: d.coord, Now: d.now}.Kept(ctx)
}

// keptSecrets is the store as the package m may use it, nil for one that
// offers no sign-in.
func (d *daemon) keptSecrets(m protocol.Manifest) extension.KeptSecrets {
	if len(m.Provides.SignIns) == 0 {
		return nil
	}
	return lateKeeper{d, m.Name}
}

// lateKeeper finds the store at each call: a package's first configure comes
// before the daemon has finished opening.
type lateKeeper struct {
	d   *daemon
	ext string
}

func (k lateKeeper) KeepSecret(ctx context.Context, name, value string) error {
	return k.d.secretKeeper().For(k.ext).KeepSecret(ctx, name, value)
}
func (k lateKeeper) KeptSecret(ctx context.Context, name string) (string, error) {
	return k.d.secretKeeper().For(k.ext).KeptSecret(ctx, name)
}
func (k lateKeeper) DropSecret(ctx context.Context, name string) error {
	return k.d.secretKeeper().For(k.ext).DropSecret(ctx, name)
}

// daemonSignIns runs the packages' sign-ins for the management API. A
// package's sign-ins are the names it keeps, so a name says whose it is.
type daemonSignIns struct{ d *daemon }

var _ management.SignIns = daemonSignIns{}

// provider is the running package of that name, started if it isn't running.
func (s daemonSignIns) provider(ctx context.Context, name string) (extension.SignInProvider, error) {
	c := s.d.catalogueEntry(name)
	if c == nil || len(c.m.Provides.SignIns) == 0 {
		return nil, storage.ErrNotFound
	}
	r := s.d.runningRemote(name)
	if r == nil {
		s.d.startOnDemand(s.d.lifetime(), name)
		r = s.d.runningRemote(name)
	}
	if r == nil {
		return nil, &extension.OperationError{Code: "extension_not_running", Message: "the " + name + " extension isn't running and couldn't be started; open-conduit doctor says why"}
	}
	return r.SignIns(), nil
}

// keeper is the package that keeps the sign-in of that name.
func (s daemonSignIns) keeper(ctx context.Context, name string) (extension.SignInProvider, string, error) {
	kept, err := s.d.keptNames(ctx)
	if err != nil {
		return nil, "", err
	}
	owner, ok := kept[name]
	if !ok {
		return nil, "", storage.ErrNotFound
	}
	p, err := s.provider(ctx, owner)
	return p, owner, err
}

func (s daemonSignIns) Start(ctx context.Context, kind string, in extension.SignInStart, refs map[string]string) (extension.SignInPage, error) {
	owner, own, ok := strings.Cut(kind, ".")
	if !ok {
		return extension.SignInPage{}, storage.ErrNotFound
	}
	c := s.d.catalogueEntry(owner)
	if c == nil {
		return extension.SignInPage{}, storage.ErrNotFound
	}
	var decl *protocol.SignInDecl
	for i := range c.m.Provides.SignIns {
		if c.m.Provides.SignIns[i].Name == own {
			decl = &c.m.Provides.SignIns[i]
		}
	}
	if decl == nil {
		return extension.SignInPage{}, storage.ErrNotFound
	}
	if err := checkSignInArgs(decl, in.Args); err != nil {
		return extension.SignInPage{}, err
	}
	kept, err := s.d.keptNames(ctx)
	if err != nil {
		return extension.SignInPage{}, err
	}
	if other := kept[in.Name]; other != "" && other != owner {
		return extension.SignInPage{}, extension.ErrSecretTaken
	}
	in.Kind, in.Secrets = own, map[string]string{}
	resolver := s.d.resolver.For(owner)
	for name, ref := range refs {
		v, err := resolver.ResolveNamed(ctx, name, ref)
		if err != nil {
			return extension.SignInPage{}, &extension.OperationError{Code: "secret_unavailable", Message: "the secret " + name + " couldn't be read: " + config.SecretCode(err)}
		}
		in.Secrets[name] = v
	}
	p, err := s.provider(ctx, owner)
	if err != nil {
		return extension.SignInPage{}, err
	}
	page, err := p.StartSignIn(ctx, in)
	s.log("sign-in started", in.Name, owner, err)
	return page, err
}

func checkSignInArgs(decl *protocol.SignInDecl, args map[string]string) error {
	bad := func(msg string) error {
		return &extension.OperationError{Code: extension.ProbeInvalidInput, Message: msg}
	}
	known := map[string]bool{}
	for _, a := range decl.Args {
		known[a.Name] = true
		if a.Required && args[a.Name] == "" {
			return bad("the sign-in needs " + a.Name + ": " + a.Summary)
		}
	}
	for name, v := range args {
		if !known[name] {
			return bad("the sign-in takes no argument of that name")
		}
		if len(v) > 4<<10 {
			return bad("an argument is too long")
		}
	}
	return nil
}

func (s daemonSignIns) Complete(ctx context.Context, r extension.SignInReturn) (extension.SignIn, error) {
	p, owner, err := s.keeper(ctx, r.Name)
	if err != nil {
		return extension.SignIn{}, err
	}
	done, err := p.CompleteSignIn(ctx, r)
	s.log("sign-in completed", r.Name, owner, err)
	done.Kind = owner + "." + done.Kind
	return done, err
}

// List asks each package that keeps a name for its sign-ins, and shows only
// the names it does keep.
func (s daemonSignIns) List(ctx context.Context) ([]extension.SignIn, error) {
	kept, err := s.d.keptNames(ctx)
	if err != nil {
		return nil, err
	}
	owners := map[string]bool{}
	for _, owner := range kept {
		owners[owner] = true
	}
	var out []extension.SignIn
	for owner := range owners {
		p, err := s.provider(ctx, owner)
		if err != nil {
			// Its package has been removed, or won't start: the secrets stay
			// listed and removable under /secrets.
			continue
		}
		list, err := p.SignIns(ctx)
		if err != nil {
			return nil, err
		}
		for _, x := range list {
			if kept[x.Name] == owner {
				x.Kind = owner + "." + x.Kind
				out = append(out, x)
			}
		}
	}
	return out, nil
}

func (s daemonSignIns) Forget(ctx context.Context, name string) error {
	p, owner, err := s.keeper(ctx, name)
	if err != nil {
		return err
	}
	err = p.ForgetSignIn(ctx, name)
	s.log("sign-in forgotten", name, owner, err)
	return err
}

// log records each step by name, never with what crossed in it.
func (s daemonSignIns) log(msg, name, owner string, err error) {
	if err != nil {
		code := errorCode(err)
		var refused *extension.OperationError
		if errors.As(err, &refused) {
			code = refused.Code
		}
		s.d.log.Warn(msg+": failed", "sign_in", name, "extension", owner, "code", code)
		return
	}
	s.d.log.Info(msg, "sign_in", name, "extension", owner)
}

// keepsSecrets are the packages that keep a secret in the daemon's store. One
// runs while it does, so that it can renew a sign-in, and give it up once the
// entry that used it has gone.
func (d *daemon) keepsSecrets(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if d.coord == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	kept, _ := d.keptNames(ctx)
	for _, owner := range kept {
		out[owner] = true
	}
	return out
}
