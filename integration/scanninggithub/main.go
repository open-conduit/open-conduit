// Command scanninggithub is the GitHub extension over an SDK store that
// answers CorrelationEvents from the whole Event log, as 10.2.0's did (#1688):
// the answers are right and their cost follows the log. The release's scale
// check has to fail on it (TestScaleHoldStep).
// It is test support, never part of a release.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension/inproc"
	gh "github.com/open-conduit/open-conduit/extensions/github"
	githubext "github.com/open-conduit/open-conduit/extensions/github/pkg"
	"github.com/open-conduit/open-conduit/protocol/sdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/inprocsdk"
	"github.com/open-conduit/open-conduit/storage"
)

func main() {
	m := githubext.Manifest()
	m.Command = []string{"./scanninggithub"}
	b, err := inprocsdk.New(scanning{gh.New()}, m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if sdk.PackageCommand(os.Args[1:], b.Extension().Manifest, nil, os.Stdout) {
		return
	}
	_ = b.Serve()
}

type scanning struct{ *gh.Extension }

func (x scanning) Start(ctx context.Context, h inproc.Host) error {
	h.Store = scanningStore{h.Store}
	return x.Extension.Start(ctx, h)
}

type scanningStore struct{ storage.Store }

func (s scanningStore) Transact(ctx context.Context, g storage.Guard, fn func(storage.Tx) error) error {
	return s.Store.Transact(ctx, g, func(tx storage.Tx) error { return fn(scanningTx{tx}) })
}

type scanningTx struct{ storage.Tx }

func (t scanningTx) CorrelationEvents(key domain.CorrelationKey, after uint64, limit int) ([]domain.AcceptedEvent, error) {
	all, err := t.Events(after, 0)
	if err != nil {
		return nil, err
	}
	out := []domain.AcceptedEvent{}
	for _, a := range all {
		if k := a.Event.CorrelationKey; k != nil && *k == key && (limit <= 0 || len(out) < limit) {
			out = append(out, a)
		}
	}
	return out, nil
}
