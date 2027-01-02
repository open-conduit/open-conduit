package chatcompletions

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol"
)

func TestOffers(t *testing.T) {
	all := []string{"github.issue.view", "github.pr.merge", "slack.reply"}
	for _, c := range []struct{ operations, want []string }{
		{nil, all},
		{[]string{"github.*"}, all[:2]},
		{[]string{"!github.pr.merge"}, []string{"github.issue.view", "slack.reply"}},
		{[]string{"!github.*"}, all[2:]},
		{[]string{"github.*", "!github.pr.merge"}, all[:1]},
		{[]string{"!github.pr.merge", "github.pr.merge"}, nil},
	} {
		var got []string
		for _, op := range all {
			if (Config{Operations: c.operations}).offers(op) {
				got = append(got, op)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%v: offers %v, want %v", c.operations, got, c.want)
		}
	}
}

func TestConfigCheckFindsAnOperationNotGranted(t *testing.T) {
	config, err := json.Marshal(map[string]any{"base_url": "https://x.example/v1", "model": "m",
		"operations": []string{"wait", "github.issue.*", "slack.reply", "github.isue.view", "linear.*", "!github.pr.merge"}})
	if err != nil {
		t.Fatal(err)
	}
	b := protocol.CheckBinding{Name: "triage", Executor: Name, Config: config, Operations: []string{"wait", "github.issue.view"}, OfferedOperations: []string{"slack.reply"}}
	res := ConfigCheck().Run(context.Background(), protocol.CheckConfig{Scopes: []protocol.CheckScope{{ID: "eng", Bindings: []protocol.CheckBinding{b}}}})
	if len(res.Items) != 2 || !strings.Contains(res.Items[0], "github.isue.view") || !strings.Contains(res.Items[1], "linear.*") {
		t.Fatalf("got %v", res.Items)
	}
}
