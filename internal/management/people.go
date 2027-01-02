package management

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// What people who sign in through a trusted issuer are called. An actor is
// operator:<issuer>:<subject>, which is all that is ever recorded on what
// they do, since names change and aren't unique. The name the issuer last
// gave a person is kept apart, under their actor, and only views read it.

// personRecord is what the host keeps of a person a trusted issuer named.
type personRecord struct{ Name string }

// personPrefix is where the people of issuer are kept, by subject. An
// issuer's ID holds no ":".
func personPrefix(issuer string) string { return "person/" + issuer + ":" }

// keepName records what issuer's latest credential for subject calls them;
// one that gives no name drops the name kept before it. It only changes what
// views show, so a failure never refuses the person: they go by the name kept
// before, or by their subject.
func (s *Server) keepName(ctx context.Context, issuer, subject, name string) {
	name = extension.Clip(name, extension.MaxEventAuthor)
	key := personPrefix(issuer) + subject
	kept := ""
	if err := s.read(ctx, func(tx storage.Tx) error {
		var err error
		kept, err = personName(tx, key)
		return err
	}); err != nil || kept == name {
		return
	}
	_ = s.o.Store.Transact(ctx, storage.Guard{Now: s.o.Now()}, func(tx storage.Tx) error {
		// An issuer removed meanwhile took its people's names with it.
		if _, err := tx.Get(authNamespace, "issuer/"+issuer); err != nil {
			return err
		}
		if name == "" {
			if err := tx.Delete(authNamespace, key); !errors.Is(err, storage.ErrNotFound) {
				return err
			}
			return nil
		}
		b, err := json.Marshal(personRecord{Name: name})
		if err != nil {
			return err
		}
		return tx.Put(authNamespace, key, b)
	})
}

// personName is the name kept under key, "" for none.
func personName(tx storage.Tx, key string) (string, error) {
	b, err := tx.Get(authNamespace, key)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var r personRecord
	err = json.Unmarshal(b, &r)
	return r.Name, err
}

// forgetPeople drops the names of issuer's people.
func forgetPeople(tx storage.Tx, issuer string) error {
	rows, err := tx.List(authNamespace, personPrefix(issuer))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := tx.Delete(authNamespace, row.Key); err != nil {
			return err
		}
	}
	return nil
}

// actorNames are the names kept for some actors.
type actorNames map[string]string

// of is what actor is called: the name its issuer gave it, else actorName.
func (n actorNames) of(actor string) string {
	if name := n[actor]; name != "" {
		return name
	}
	return actorName(actor)
}

// namesOf reads the names kept for those of actors a trusted issuer named. A
// name that can't be read is left out, so the view shows the actor's ID.
func (s *Server) namesOf(ctx context.Context, actors []string) actorNames {
	keys := map[string]string{}
	for _, a := range actors {
		id, ok := strings.CutPrefix(a, extension.CallerOperator+":")
		if issuer, subject, issued := strings.Cut(id, ":"); ok && issued {
			keys[a] = personPrefix(issuer) + subject
		}
	}
	if len(keys) == 0 {
		return nil
	}
	out := actorNames{}
	_ = s.read(ctx, func(tx storage.Tx) error {
		clear(out)
		for actor, key := range keys {
			name, err := personName(tx, key)
			if err != nil {
				return err
			}
			out[actor] = name
		}
		return nil
	})
	return out
}

// nameAuthors makes the person each description names by actor (By) its
// Author.
func nameAuthors[K comparable](ctx context.Context, s *Server, said map[K]extension.EventDescription) {
	var by []string
	for _, d := range said {
		if d.By != "" {
			by = append(by, d.By)
		}
	}
	names := s.namesOf(ctx, by)
	for k, d := range said {
		if d.By != "" {
			d.Author = names.of(d.By)
			said[k] = d
		}
	}
}

// actorName is what an Event's Actor is called when no issuer gave it a name:
// an operator's ID, and for the owner's own credential, which names nobody,
// "The operator".
func actorName(actor string) string {
	_, id, ok := strings.Cut(actor, ":")
	if !ok || id == "" || actor == extension.LocalOperator.String() {
		return "The operator"
	}
	return extension.Clip(id, extension.MaxEventAuthor)
}
