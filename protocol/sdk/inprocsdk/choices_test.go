package inprocsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extension/inproc"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/sdk/inprocsdk"
	"github.com/open-conduit/open-conduit/protocol/sdk/sdktest"
)

// roomy is acme with an entry field, room, whose choices it lists.
type roomy struct {
	*acme
	asked []extension.ChoiceQuery
	list  extension.ChoiceList
	err   error
}

func (x *roomy) Types() []inproc.ConfigType {
	types := x.acme.Types()
	types[0].Choices = []string{"room"}
	return types
}

func (x *roomy) Choices(_ context.Context, q extension.ChoiceQuery) (extension.ChoiceList, error) {
	x.asked = append(x.asked, q)
	return x.list, x.err
}

// What a field can name crosses as the extension gave it, and so does why it
// couldn't be read; a field the type doesn't declare is never asked about.
func TestChoicesAreCarried(t *testing.T) {
	ctx := context.Background()
	x := &roomy{acme: &acme{}, list: extension.ChoiceList{Items: []extension.Choice{{Value: "R1", Name: "Atrium"}, {Value: "R2", Private: true}}, Truncated: true}}
	b, err := inprocsdk.New(x, base())
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Extension().Manifest.Provides.Extensions[0].Choices; !slices.Equal(got, []string{"room"}) {
		t.Fatalf("the manifest declares choices of %v", got)
	}
	h := sdktest.New(t, b.Extension())
	if _, err := h.Configure(ctx, protocol.ConfigureParams{Entries: []protocol.ConfigEntry{{ScopeID: "eng", Type: "acme", Name: "plain", Config: json.RawMessage(`{}`)}}}); err != nil {
		t.Fatal(err)
	}
	q := extension.ChoiceQuery{Scope: "eng", Type: "acme", Entry: "plain", Field: "room"}
	got, err := h.Choices(ctx, q)
	if err != nil || !slices.Equal(got.Items, x.list.Items) || !got.Truncated || !slices.Equal(x.asked, []extension.ChoiceQuery{q}) {
		t.Fatalf("listed %+v %v, asked %+v", got, err, x.asked)
	}
	x.list, x.err = extension.ChoiceList{}, &extension.OperationError{Code: "acme_closed", Message: "acme is closed"}
	var refusal *extension.OperationError
	if _, err := h.Choices(ctx, q); !errors.As(err, &refusal) || *refusal != (extension.OperationError{Code: "acme_closed", Message: "acme is closed"}) {
		t.Fatalf("a refusal crossed as %v", err)
	}
	q.Field = "floor"
	if _, err := h.Choices(ctx, q); err == nil || len(x.asked) != 2 {
		t.Fatalf("a field that isn't declared: %v, asked %+v", err, x.asked)
	}
}
