package sdk

import "testing"

func TestEraseLine(t *testing.T) {
	ids := []string{"work/1", "work/1/attempt/1", "evt-7"}
	for name, c := range map[string]struct{ line, want string }{
		"a run's end": {
			`{"time":"2026-12-27T04:36:50.05Z","msg":"execution.finished","work_id":"work/1","attributes":{"execution.duration_ms":"344","outcome.kind":"completed","outcome.summary":"zanzibar"},"usage":{"input_tokens":12}}` + "\n",
			`{"time":"2026-12-27T04:36:50.05Z","msg":"execution.finished","work_id":"work/1","attributes":{"execution.duration_ms":"344","outcome.kind":"completed","outcome.summary":""},"usage":{"input_tokens":12}}` + "\n",
		},
		"who sent it": {
			`{"msg":"event.accepted","event_id":"evt-7","attributes":{"event.actor":"github:alice","event.type":"issue.open"}}`,
			`{"msg":"event.accepted","event_id":"evt-7","attributes":{"event.actor":"","event.type":"issue.open"}}`,
		},
		"an operator": {
			`{"msg":"event.accepted","event_id":"evt-7","attributes":{"event.actor":"operator:olive"}}`,
			`{"msg":"event.accepted","event_id":"evt-7","attributes":{"event.actor":"operator:olive"}}`,
		},
		"an extension's own fields": {
			`{"event":"x.said","properties":{"work":"work/1","list":["ask me","ok",3,null,true],"link":"https://example.com/zanzibar"}}`,
			`{"event":"x.said","properties":{"work":"work/1","list":["","ok",3,null,true],"link":""}}`,
		},
		"another Work's": {
			`{"msg":"execution.finished","work_id":"work/2","attributes":{"outcome.summary":"timbuktu"}}`,
			`{"msg":"execution.finished","work_id":"work/2","attributes":{"outcome.summary":"timbuktu"}}`,
		},
		"text that names it":          {"level=WARN msg=\"it said zanzibar\" work=work/1\n", ""},
		"text that doesn't":           {"level=WARN msg=\"it said timbuktu\"\n", "level=WARN msg=\"it said timbuktu\"\n"},
		"a line cut off by a crash":   {`{"msg":"execution.finished","work_id":"work/1","attributes":{"outcome.summary":"zanz`, ""},
		"a value that isn't a record": {`"work/1 said zanzibar"`, ""},
	} {
		if got := string(EraseLine([]byte(c.line), ids)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
}
