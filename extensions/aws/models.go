package aws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extensions/aws/sigv4"
	"github.com/open-conduit/open-conduit/protocol/sdk"
)

// modelProbe is the smallest call Amazon Bedrock takes for a Claude model: one
// word in, one token out. Only a call proves that one will work: it needs the
// role's permission, the account's access to the model, and the model in the
// region, and no free call answers for all three.
const modelProbe = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`

// modelProbeBudget bounds the whole check, inside the host's deadline for a
// doctor entry (20s).
const modelProbeBudget = 15 * time.Second

// ModelError is Amazon Bedrock's refusal of a call: its HTTP status and AWS's
// error code, never its message, which may echo the request.
type ModelError struct {
	Status int
	Code   string
}

func (e *ModelError) Error() string { return fmt.Sprintf("bedrock answered %d %s", e.Status, e.Code) }

// checkModels is the deep doctor check of the models the roles list: each role
// is assumed, as a run's would be, and each of its models called once in the
// connection's region.
func (st *state) checkModels(ctx context.Context, _ *sdk.Host, deep bool) (string, error) {
	if !deep {
		return "run doctor --check-secrets to call each role's models", nil
	}
	ctx, cancel := context.WithTimeout(ctx, modelProbeBudget)
	defer cancel()
	type probe struct {
		label string
		err   error
	}
	var probes []*probe
	var wg sync.WaitGroup
	for _, e := range st.list() {
		for _, r := range e.settings.Roles {
			var mine []*probe
			for _, m := range r.Models {
				mine = append(mine, &probe{label: fmt.Sprintf("%s role %s, %s in %s", e.name, r.Name, m, e.conn.Region)})
			}
			probes = append(probes, mine...)
			if len(mine) == 0 {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := e.sts.AssumeRole(ctx, AssumeRequest{RoleARN: r.ARN, SessionName: doctorSession, Duration: MinDuration, ExternalID: r.ExternalID})
				var calls sync.WaitGroup
				for i, p := range mine {
					if p.err = err; err != nil {
						continue
					}
					calls.Add(1)
					go func() {
						defer calls.Done()
						p.err = st.callModel(ctx, e, c.Keys, r.Models[i])
					}()
				}
				calls.Wait()
			}()
		}
	}
	wg.Wait()
	var ok, refused []string
	for _, p := range probes {
		if p.err != nil {
			refused = append(refused, p.label+": "+describeModel(p.err))
			continue
		}
		ok = append(ok, p.label)
	}
	if len(refused) > 0 {
		return failed(strings.Join(refused, "; "))
	}
	if len(ok) == 0 {
		return "no AWS role lists models to check", nil
	}
	return "called " + strings.Join(ok, "; "), nil
}

// callModel calls a model as an agent's turn does, which streams its answer
// and so needs bedrock:InvokeModelWithResponseStream, and reads no answer: a
// call Bedrock takes has passed every check it makes of one.
func (st *state) callModel(ctx context.Context, e *entry, k Keys, model string) error {
	base := strings.TrimSuffix(e.conn.RunEndpoint, "/")
	if base == "" {
		base = "https://" + regionalHost("bedrock-runtime", e.conn.Region)
	}
	// An ID can hold a colon, and an inference profile's ARN slashes too.
	id := strings.ReplaceAll(url.QueryEscape(model), "+", "%20")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/model/"+id+"/invoke-with-response-stream", bytes.NewReader([]byte(modelProbe)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	sigv4.Sign(req, []byte(modelProbe), sigv4.Key{ID: k.AccessKeyID, Secret: k.SecretAccessKey, Token: k.SessionToken}, e.conn.Region, "bedrock", st.o.Now())
	var client http.Client
	if st.o.HTTP != nil {
		client = *st.o.HTTP
	}
	// Never follow a redirect: a signed request goes only where it was
	// signed for.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	// The header is the code, or the code and a URL after a colon.
	code, _, _ := strings.Cut(resp.Header.Get("X-Amzn-Errortype"), ":")
	return &ModelError{Status: resp.StatusCode, Code: code}
}

// describeModel is a failed model call as the operator can act on it.
func describeModel(err error) string {
	var me *ModelError
	var se *STSError
	switch {
	case errors.As(err, &me):
	case errors.As(err, &se), errors.Is(err, ErrNoBaseIdentity):
		return "the role can't be assumed: " + describe(err)
	default:
		return "AWS could not be reached"
	}
	said := fmt.Sprintf("HTTP %d", me.Status)
	if me.Code != "" {
		said += " " + me.Code
	}
	switch me.Status {
	case http.StatusForbidden:
		return "Bedrock refused the call (" + said + "): the role's policy must allow bedrock:InvokeModelWithResponseStream on the model and its inference profile, and the account must have access to the model"
	case http.StatusBadRequest, http.StatusNotFound:
		return "Bedrock doesn't offer the model to this account in this region (" + said + "): check its ID and the connection's region, that the account has submitted the model's use case form, and that its data retention setting allows the model"
	case http.StatusTooManyRequests:
		return "Bedrock is limiting the account's calls to the model (" + said + "): try again, and check its quota if this goes on"
	}
	return "Bedrock could not answer (" + said + "): try again"
}
