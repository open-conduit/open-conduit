package sns

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

// What opens Work: an alarm going into ALARM, and a notification that isn't
// an alarm.
const (
	TriggerAlarm   = "alarm"
	TriggerMessage = "message"
)

// RouteConfig is an sns route's config.
type RouteConfig struct {
	// Triggers are what opens Work: TriggerAlarm (the default) and
	// TriggerMessage.
	Triggers []string `json:"triggers,omitempty"`
}

// ParseRoute parses a route's config. Its refusal is an
// *extension.ConfigError naming every field that is wrong.
func ParseRoute(raw json.RawMessage) (RouteConfig, error) {
	var c RouteConfig
	if err := extension.DecodeConfig(raw, &c); err != nil {
		return c, err
	}
	ce := &extension.ConfigError{}
	for i, t := range c.Triggers {
		if t != TriggerAlarm && t != TriggerMessage {
			ce.Add(extension.ConfigPointer("triggers", i), "unknown_trigger", "triggers must be "+TriggerAlarm+" or "+TriggerMessage)
		}
	}
	if len(c.Triggers) == 0 {
		c.Triggers = []string{TriggerAlarm}
	}
	return c, ce.Err()
}

// Route is the `sns` route handler. An alarm has one Work at a time: going
// into ALARM opens it, every later change of state is its input while it is
// live, and going into ALARM once it has finished opens a successor (the
// alarm's next generation), since an alarm that repeats is news each time.
// Going back to OK, or to INSUFFICIENT_DATA, opens nothing. Any other
// notification is Work of its own on a route that takes them.
type Route struct{}

var (
	_ extension.RouteHandler = Route{}
	_ extension.RouteSampler = Route{}
)

func (Route) Match(_ context.Context, in extension.RouteInput) (extension.RouteDecision, error) {
	e := in.Event.Event
	if e.CorrelationKey == nil || e.CorrelationKey.Source != e.Source || !strings.HasPrefix(e.Source, Name+"/"+string(in.Scope.ID)+"/") {
		return extension.Skip("not from one of this scope's SNS entries"), nil
	}
	cfg, err := ParseRoute(in.Route.Config.Data)
	if err != nil {
		return extension.Skip("the route config is unreadable"), nil
	}
	switch e.Type {
	case TypeMessage:
		return matchMessage(e, cfg), nil
	case TypeAlarmFired, TypeAlarmOK, TypeAlarmInsufficient:
		return matchAlarm(e, cfg, in.Work), nil
	}
	return extension.Skip("not an SNS notification"), nil
}

func matchMessage(e domain.Event, cfg RouteConfig) extension.RouteDecision {
	if !slices.Contains(cfg.Triggers, TriggerMessage) {
		return extension.Skip("a notification that isn't an alarm, which this route doesn't take")
	}
	var p MessagePayload
	if e.Data.Schema != SchemaMessage || json.Unmarshal(e.Data.Data, &p) != nil {
		return extension.Skip("the notification's data is unreadable")
	}
	return extension.RouteDecision{Match: true, CreateID: domain.ID(e.Source + "/" + e.CorrelationKey.ExternalID), Kind: KindMessage,
		Display: &domain.WorkDisplay{Title: extension.Clip(p.Title, extension.MaxDisplayTitle)}, Reason: "a notification that isn't an alarm"}
}

func matchAlarm(e domain.Event, cfg RouteConfig, work *domain.Work) extension.RouteDecision {
	if work != nil && work.Kind != KindAlarm {
		return extension.Skip("the alarm's key is owned by other Work")
	}
	if work != nil && !work.State.Terminal() {
		return extension.RouteDecision{Match: true, Reason: "a change to an alarm that has Work"}
	}
	if e.Type != TypeAlarmFired {
		return extension.Skip("an alarm without live Work that isn't in ALARM")
	}
	if !slices.Contains(cfg.Triggers, TriggerAlarm) {
		return extension.Skip("an alarm, which this route doesn't take")
	}
	var p AlarmPayload
	if e.Data.Schema != SchemaAlarm || json.Unmarshal(e.Data.Data, &p) != nil || p.ARN == "" {
		return extension.Skip("the alarm's data is unreadable")
	}
	d := extension.RouteDecision{Match: true, CreateID: AlarmWork(e.Source, p.ARN), Kind: KindAlarm, Display: AlarmDisplay(p), Reason: "an alarm that fired"}
	if work != nil {
		// The successor's own key names the generation. No Event carries
		// it: the alarm's key still leads here, through the finished Work.
		d.Successor, d.CreateID, d.Reason = true, nextGeneration(work.ID), "an alarm that fired again after its Work finished"
		d.AttachKeys = []domain.CorrelationKey{{Source: e.Source, ExternalID: strings.TrimPrefix(string(d.CreateID), e.Source+"/")}}
	}
	return d
}

// AlarmWork is the ID of an alarm's first Work. It holds the ARN's digest,
// since an alarm's name may be long and may itself end like a generation.
func AlarmWork(source, arn string) domain.ID {
	return domain.ID(source + "/alarm/" + digest(arn)[:32])
}

// nextGeneration is the ID of the Work that succeeds an alarm's finished
// Work: <first Work>/g2, then /g3 and on.
func nextGeneration(id domain.ID) domain.ID {
	base, n := string(id), 1
	if i := strings.LastIndex(base, "/g"); i >= 0 {
		if g, err := strconv.Atoi(base[i+2:]); err == nil && g > 1 {
			base, n = base[:i], g
		}
	}
	return domain.ID(base + "/g" + strconv.Itoa(n+1))
}

// AlarmDisplay is what an alarm's Work shows: its name, and a link to it in
// the CloudWatch console.
func AlarmDisplay(p AlarmPayload) *domain.WorkDisplay {
	d := &domain.WorkDisplay{Title: extension.Clip(p.Title, extension.MaxDisplayTitle), Ref: extension.Clip(p.Region, extension.MaxDisplayRef)}
	if p.URL != "" {
		d.Links = []domain.Link{{Label: "CloudWatch alarm", URL: p.URL}}
	}
	return d
}

// sampleAlarm is what CloudWatch sends for the samples' alarm.
const sampleAlarm = `{"AlarmName":"orders-queue-depth","AlarmDescription":"Orders are backing up. Check the worker's logs first.","AWSAccountId":"123456789012",` +
	`"NewStateValue":%q,"OldStateValue":%q,"NewStateReason":"Threshold Crossed: 1 datapoint [250.0] was greater than the threshold (100.0).","StateChangeTime":%q,` +
	`"Region":"EU (Ireland)","AlarmArn":"arn:aws:cloudwatch:eu-west-1:123456789012:alarm:orders-queue-depth","OKActions":["arn:aws:sns:eu-west-1:123456789012:alarms"],` +
	`"Trigger":{"MetricName":"ApproximateNumberOfMessagesVisible","Namespace":"AWS/SQS","StatisticType":"Statistic","Statistic":"AVERAGE","Dimensions":[{"value":"orders","name":"QueueName"}],` +
	`"Period":300,"EvaluationPeriods":1,"DatapointsToAlarm":1,"ComparisonOperator":"GreaterThanThreshold","Threshold":100.0}}`

const sampleTopic = "arn:aws:sns:eu-west-1:123456789012:alarms"

// Samples offers, for each of the scope's entries, an alarm firing, the
// same alarm clearing, and a notification that isn't an alarm.
func (Route) Samples(ctx context.Context, in extension.SampleInput) []extension.RouteSample {
	var meta struct {
		Extensions []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"extensions"`
	}
	if json.Unmarshal(in.Scope.Config.Data, &meta) != nil {
		return nil
	}
	var out []extension.RouteSample
	for _, x := range meta.Extensions {
		if x.Type != Name {
			continue
		}
		ns := Namespace(string(in.Scope.ID), x.Name)
		at := in.Now.UTC().Format("2006-01-02T15:04:05.000-0700")
		for _, s := range []struct{ id, title, message string }{
			{"alarm-fired", "An alarm fires", fmt.Sprintf(sampleAlarm, stateAlarm, stateOK, at)},
			{"alarm-ok", "An alarm clears", fmt.Sprintf(sampleAlarm, stateOK, stateAlarm, at)},
			{"message", "A notification that isn't an alarm", "Your budget has passed 80% of its limit."},
		} {
			body, _ := json.Marshal(notification{Topic: sampleTopic, Message: s.message})
			r, err := (&Ingress{Namespace: ns}).Push(ctx, extension.Source{Namespace: ns, ScopeID: in.Scope.ID},
				extension.Delivery{ID: "sample-" + s.id, ReceivedAt: in.Now, ContentType: ContentType, Body: body})
			if err != nil {
				continue
			}
			out = append(out, extension.RouteSample{ID: s.id + "/" + x.Name, Title: s.title, Event: r.Events[0]})
		}
	}
	return out
}
