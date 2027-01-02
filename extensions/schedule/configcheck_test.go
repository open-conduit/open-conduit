package schedule_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension/inproc"
	sc "github.com/open-conduit/open-conduit/extensions/schedule"
	"github.com/open-conduit/open-conduit/protocol"
)

func scheduleEntry(scope, jobs string) protocol.CheckEntry {
	return protocol.CheckEntry{Name: "jobs", Type: sc.Type, SecretNames: []string{"hook"},
		Config: json.RawMessage(fmt.Sprintf(`{"namespace":"schedule/%s","scope":%q,"webhook_secret":"hook","jobs":[%s]}`, scope, scope, jobs))}
}

func scheduleRoute(name, config string) protocol.CheckRoute {
	return protocol.CheckRoute{Name: name, Handler: sc.Type, Binding: "b", Config: json.RawMessage(config)}
}

func inherited(r protocol.CheckRoute) protocol.CheckRoute { r.Inherited = true; return r }

func TestConfigCheck(t *testing.T) {
	const nightly, refresh = `{"name":"nightly","cron":"0 7 * * *"}`, `{"name":"refresh","every_minutes":60}`
	const pushed = `{"name":"deploy","on":{"webhook":true}},{"name":"red","on":{"events":["check_suite.completed"]}}`
	ops := func(jobs string, routes ...protocol.CheckRoute) protocol.CheckScope {
		return protocol.CheckScope{ID: "ops", Entries: []protocol.CheckEntry{scheduleEntry("ops", jobs)}, Routes: routes}
	}
	for name, c := range map[string]struct {
		scopes   []protocol.CheckScope
		webhooks bool
		want     []string // what each warning holds, in order
	}{
		"each job has its route":      {scopes: []protocol.CheckScope{ops(nightly+","+refresh, scheduleRoute("n", `{"jobs":["nightly"]}`), scheduleRoute("r", `{"jobs":["refresh"]}`))}},
		"a route that takes them all": {scopes: []protocol.CheckScope{ops(nightly+","+refresh, scheduleRoute("all", `{}`))}},
		"a route names a job there isn't": {scopes: []protocol.CheckScope{ops(nightly, scheduleRoute("n", `{"jobs":["nightly","nigthly"]}`))},
			want: []string{"scope ops route n names jobs that no schedule entry of the scope has, so it takes nothing for them: nigthly;"}},
		"a job has no route": {scopes: []protocol.CheckScope{ops(nightly+","+refresh, scheduleRoute("n", `{"jobs":["nightly"]}`))},
			want: []string{"scope ops entry jobs: no schedule route of the scope takes these jobs, so they never run: refresh;"}},
		"another handler's route isn't one": {scopes: []protocol.CheckScope{ops(nightly, protocol.CheckRoute{Name: "m", Handler: "manual"})}, want: []string{"never run: nightly;"}},
		"a route with no entry": {scopes: []protocol.CheckScope{{ID: "ops", Routes: []protocol.CheckRoute{scheduleRoute("all", `{}`)}}},
			want: []string{"scope ops route all takes scheduled jobs, and the scope has no schedule entry"}},
		"a route from the parent is reported there": {scopes: []protocol.CheckScope{{ID: "ops", Routes: []protocol.CheckRoute{inherited(scheduleRoute("all", `{"jobs":["x"]}`))}}}},
		"a parent holds the route and its child the entry": {scopes: []protocol.CheckScope{
			{ID: "top", Routes: []protocol.CheckRoute{scheduleRoute("n", `{"jobs":["nightly"]}`)}}, ops(nightly, inherited(scheduleRoute("n", `{"jobs":["nightly"]}`)))}},
		"and a job neither has": {scopes: []protocol.CheckScope{
			{ID: "top", Routes: []protocol.CheckRoute{scheduleRoute("n", `{"jobs":["nightly","gone"]}`)}}, ops(nightly, inherited(scheduleRoute("n", `{"jobs":["nightly","gone"]}`)))},
			want: []string{"scope top route n names jobs that no schedule entry of the scope has, so it takes nothing for them: gone;"}},
		"pushed jobs with a listener": {scopes: []protocol.CheckScope{ops(pushed, scheduleRoute("all", `{}`))}, webhooks: true},
		"and without one": {scopes: []protocol.CheckScope{ops(pushed+","+nightly, scheduleRoute("all", `{}`))},
			want: []string{"no webhook listener to receive them, so unless serve is started with --webhook-addr nothing sent starts them: deploy, red; set settings.webhooks"}},
		"an event GitHub doesn't send": {scopes: []protocol.CheckScope{ops(`{"name":"red","on":{"events":["push","pull_request_target","Release.published"]}}`, scheduleRoute("all", `{}`))}, webhooks: true,
			want: []string{"job red has pull_request_target in on.events", "job red has Release.published in on.events"}},
		"ones it does": {scopes: []protocol.CheckScope{ops(`{"name":"red","on":{"events":["push","workflow_run.completed","merge_group","exemption_request_secret_scanning"]}}`, scheduleRoute("all", `{}`))}, webhooks: true},
	} {
		checks := sc.New().Checks()
		check := checks[len(checks)-1]
		if !check.Config {
			t.Fatal("config check wouldn't run it")
		}
		r := check.Run(context.Background(), protocol.CheckConfig{Scopes: c.scopes, Webhooks: c.webhooks})
		ok := len(r.Items) == len(c.want) && (r.Status == inproc.CheckWarn) == (len(c.want) > 0)
		for i := range c.want {
			ok = ok && strings.Contains(r.Items[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %s %q; want %q", name, r.Status, r.Items, c.want)
		}
	}
}
