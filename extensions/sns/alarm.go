package sns

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The states of a CloudWatch alarm.
const (
	stateAlarm        = "ALARM"
	stateOK           = "OK"
	stateInsufficient = "INSUFFICIENT_DATA"
)

// alarm is what CloudWatch puts in the Message of a notification when an
// alarm changes state. A metric alarm has a Trigger, a composite one an
// AlarmRule.
type alarm struct {
	AlarmName        string
	AlarmDescription string
	AWSAccountID     string `json:"AWSAccountId"`
	NewStateValue    string
	OldStateValue    string
	NewStateReason   string
	StateChangeTime  string
	Region           string
	AlarmARN         string `json:"AlarmArn"`
	// OKActions is nil when the message doesn't say.
	OKActions          []string
	AlarmRule          string
	TriggeringChildren []json.RawMessage
	Trigger            *trigger
}

type trigger struct {
	MetricName         string
	Namespace          string
	Statistic          string
	ExtendedStatistic  string
	Dimensions         []dimension
	Period             int64
	EvaluationPeriods  int64
	DatapointsToAlarm  int64
	ComparisonOperator string
	Threshold          *float64
	Metrics            []metricQuery
}

type dimension struct{ Name, Value string }

// metricQuery is one input of an alarm on metric math: an expression, or a
// metric.
type metricQuery struct {
	ID         string `json:"Id"`
	Expression string
	Label      string
	Period     int64
	MetricStat *struct {
		Metric struct {
			MetricName string
			Namespace  string
			Dimensions []dimension
		}
		Period int64
		Stat   string
	}
}

// alarmARN splits an alarm's ARN: its partition, region and account.
var alarmARN = regexp.MustCompile(`^arn:(aws[a-z0-9-]*):cloudwatch:([a-z0-9-]+):([0-9]{12}):alarm:.`)

// parseAlarm reads a notification's Message as an alarm's change of state;
// false for anything else a topic carries. Only what identifies the alarm
// and its state is required: a field of a type this doesn't expect is left
// empty, since an alarm described less well still has to open its Work.
func parseAlarm(message string) (alarm, bool) {
	var a alarm
	var mistyped *json.UnmarshalTypeError
	if err := json.Unmarshal([]byte(message), &a); err != nil && !errors.As(err, &mistyped) {
		return alarm{}, false
	}
	if a.AlarmName == "" || !alarmARN.MatchString(a.AlarmARN) {
		return alarm{}, false
	}
	switch a.NewStateValue {
	case stateAlarm, stateOK, stateInsufficient:
		return a, true
	}
	return alarm{}, false
}

// changed is when the alarm changed state, or fallback when the message's
// time can't be read. CloudWatch writes 2026-12-24T19:00:00.123+0000.
func (a alarm) changed(fallback time.Time) time.Time {
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if t, err := time.Parse(layout, a.StateChangeTime); err == nil {
			return t.UTC()
		}
	}
	return fallback.UTC()
}

// place is the alarm's partition, region and account, from its ARN: the
// message's own Region is a display name ("EU (Ireland)").
func (a alarm) place() (partition, region, account string) {
	m := alarmARN.FindStringSubmatch(a.AlarmARN)
	return m[1], m[2], m[3]
}

// consoles are the CloudWatch console's domains, by partition. An alarm in
// any other has no link.
var consoles = map[string]string{
	"aws":        "console.aws.amazon.com",
	"aws-cn":     "console.amazonaws.cn",
	"aws-us-gov": "console.amazonaws-us-gov.com",
}

// consoleURL is the alarm's page in the CloudWatch console, "" when its
// partition's console isn't known.
func (a alarm) consoleURL() string {
	partition, region, _ := a.place()
	domain, ok := consoles[partition]
	if !ok {
		return ""
	}
	return "https://" + region + "." + domain + "/cloudwatch/home?region=" + region + "#alarmsV2:alarm/" + url.PathEscape(a.AlarmName)
}

// maxRule bounds how much of a composite alarm's rule, which may be 10 KB,
// the text shows, and maxInputs the metrics or children it lists.
const (
	maxRule   = 1000
	maxInputs = 10
)

// text is the alarm as an agent reads it, in Markdown: the description
// first, since that is where a team writes what to do about it.
func (a alarm) text(changed time.Time) string {
	var b strings.Builder
	if d := strings.TrimSpace(a.AlarmDescription); d != "" {
		b.WriteString("The alarm's description, written by its team:\n\n" + d + "\n\n")
	} else {
		b.WriteString("The alarm has no description.\n\n")
	}
	line := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			b.WriteString("- " + name + ": " + value + "\n")
		}
	}
	line("Reason", a.NewStateReason)
	state := a.NewStateValue
	if a.OldStateValue != "" {
		state = a.OldStateValue + " to " + state
	}
	line("Changed", state+" at "+changed.Format(time.RFC3339))
	_, region, account := a.place()
	line("Region", region+", in account "+account)
	if a.Trigger != nil {
		line("Metric", a.Trigger.metric())
		line("Threshold", a.Trigger.threshold())
	}
	if a.AlarmRule != "" {
		line("Rule", clip(a.AlarmRule, maxRule))
		line("Alarms that set it off", children(a.TriggeringChildren))
	}
	line("ARN", "`"+a.AlarmARN+"`")
	if a.neverClears() {
		b.WriteString("- The alarm has no `OK` action, so no message will say when it clears.\n")
	}
	return strings.TrimSpace(b.String())
}

// neverClears reports an alarm whose message lists its OK actions and has
// none, so nothing will announce it going back to OK. One that has any may
// announce it to another topic, so that is never a promise.
func (a alarm) neverClears() bool { return a.OKActions != nil && len(a.OKActions) == 0 }

func metricName(namespace, name string, dims []dimension, stat string) string {
	s := strings.TrimSpace(namespace + " " + name)
	var ds []string
	for _, d := range dims {
		ds = append(ds, d.Name+"="+d.Value)
	}
	if len(ds) > 0 {
		s += " (" + strings.Join(ds, ", ") + ")"
	}
	if stat != "" {
		s += ", " + stat
	}
	return s
}

func (t *trigger) metric() string {
	if len(t.Metrics) == 0 {
		if t.MetricName == "" {
			return ""
		}
		stat := strings.ToLower(t.Statistic)
		if t.ExtendedStatistic != "" {
			stat = t.ExtendedStatistic
		}
		return metricName(t.Namespace, t.MetricName, t.Dimensions, stat)
	}
	var out []string
	for i, q := range t.Metrics {
		if i == maxInputs {
			out = append(out, fmt.Sprintf("and %d more", len(t.Metrics)-i))
			break
		}
		s := q.ID + " = "
		if q.MetricStat != nil && q.MetricStat.Metric.MetricName != "" {
			m := q.MetricStat
			s += metricName(m.Metric.Namespace, m.Metric.MetricName, m.Metric.Dimensions, m.Stat)
		} else {
			s += q.Expression
		}
		if q.Label != "" {
			s += " [" + q.Label + "]"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

// comparisons word CloudWatch's operators; %s is the threshold. The last
// three compare with an anomaly detection band and have none.
var comparisons = map[string]string{
	"GreaterThanThreshold":                     "above %s",
	"GreaterThanOrEqualToThreshold":            "at or above %s",
	"LessThanThreshold":                        "below %s",
	"LessThanOrEqualToThreshold":               "at or below %s",
	"GreaterThanUpperThreshold":                "above the expected band",
	"LessThanLowerThreshold":                   "below the expected band",
	"LessThanLowerOrGreaterThanUpperThreshold": "outside the expected band",
}

func (t *trigger) threshold() string {
	value := ""
	if t.Threshold != nil {
		value = strconv.FormatFloat(*t.Threshold, 'f', -1, 64)
	}
	s, ok := comparisons[t.ComparisonOperator]
	switch {
	case !ok:
		s = strings.TrimSpace(t.ComparisonOperator + " " + value)
	case strings.Contains(s, "%s"):
		s = fmt.Sprintf(s, value)
	}
	if s == "" || t.EvaluationPeriods < 1 {
		return s
	}
	need := t.DatapointsToAlarm
	if need < 1 {
		need = t.EvaluationPeriods
	}
	period := t.Period
	for _, q := range t.Metrics {
		if period == 0 && q.MetricStat != nil {
			period = q.MetricStat.Period
		}
	}
	s += fmt.Sprintf(", for %d of the last %d periods", need, t.EvaluationPeriods)
	if period > 0 {
		s += " of " + seconds(period)
	}
	return s
}

// seconds words a period, which CloudWatch gives in seconds.
func seconds(n int64) string {
	if n%60 == 0 {
		return strconv.FormatInt(n/60, 10) + " min"
	}
	return strconv.FormatInt(n, 10) + " s"
}

// children names the alarms that changed a composite one: each is the
// alarm's ARN, or an object that holds it.
func children(raw []json.RawMessage) string {
	var out []string
	for i, r := range raw {
		if i == maxInputs {
			out = append(out, fmt.Sprintf("and %d more", len(raw)-i))
			break
		}
		var arn string
		if json.Unmarshal(r, &arn) != nil {
			var o struct{ Arn string }
			_ = json.Unmarshal(r, &o)
			arn = o.Arn
		}
		if arn != "" {
			out = append(out, "`"+arn+"`")
		}
	}
	return strings.Join(out, ", ")
}

// clip cuts s to at most n bytes at a rune boundary, saying so.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + fmt.Sprintf("… (cut: %d bytes in all)", len(s))
}
