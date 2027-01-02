package claudecode

import (
	"errors"
	"net"
	"regexp"
	"strings"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// The cloud switches of cloudEnvs this file tells apart.
const (
	bedrockEnv = "CLAUDE_CODE_USE_BEDROCK"
	mantleEnv  = "CLAUDE_CODE_USE_MANTLE"
	vertexEnv  = "CLAUDE_CODE_USE_VERTEX"
)

var (
	awsRegion    = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)
	vertexRegion = regexp.MustCompile(`^[a-z]+(-[a-z]+)+\d+$`)
)

// modelHosts are the hosts a launch must be allowed to reach for its turns,
// going by the variables claude gets: its cloud's endpoint, the provider's or
// Anthropic's. None for a cloud whose endpoint the variables don't settle (a
// region only the AWS profile names, say): asking for a host it may never
// call would refuse a grant that works.
func (c Config) modelHosts(vars map[string]string) []string {
	name := cloudOf(vars)
	if name == "" {
		return []string{c.apiHost()}
	}
	if h := cloudHost(name, vars); h != "" {
		return []string{h}
	}
	return nil
}

// cloudHost is the host and port claude sends a cloud's model calls to, ""
// when vars don't say. The names are those claude 2.1.358 connects to. The port is
// given because a container's network.allow may list the host with it.
func cloudHost(name string, vars map[string]string) string {
	base := map[string]string{bedrockEnv: "ANTHROPIC_BEDROCK_BASE_URL", vertexEnv: "ANTHROPIC_VERTEX_BASE_URL"}[name]
	switch {
	case base == "", name == bedrockEnv && switchedOn(vars[mantleEnv]):
		// Foundry, and Mantle, which beside Bedrock takes only some models.
		return ""
	case vars[base] != "":
		h, ok := providerHost(vars[base])
		if !ok {
			return ""
		}
		if _, _, err := net.SplitHostPort(h); err == nil {
			return h
		}
		if strings.HasPrefix(vars[base], "http:") {
			return h + ":80"
		}
		return h + ":443"
	case name == bedrockEnv:
		region := vars["AWS_REGION"]
		if region == "" {
			region = vars["AWS_DEFAULT_REGION"]
		}
		if !awsRegion.MatchString(region) {
			return ""
		}
		return "bedrock-runtime." + region + ".amazonaws.com:443"
	}
	for k, v := range vars {
		if v != "" && strings.HasPrefix(k, "VERTEX_REGION_") {
			return "" // a model of its own region
		}
	}
	switch region := vars["CLOUD_ML_REGION"]; {
	case region == "global":
		return "aiplatform.googleapis.com:443"
	case region == "us" || region == "eu":
		return "aiplatform." + region + ".rep.googleapis.com:443"
	case vertexRegion.MatchString(region):
		return region + "-aiplatform.googleapis.com:443"
	}
	return ""
}

// switchedOn is how claude reads an on/off variable.
func switchedOn(v string) bool { return v != "" && v != "0" && !strings.EqualFold(v, "false") }

// launchConfined makes a confined launch with its model's hosts among its
// needs. Until claude-code knew the clouds' own hosts it asked for
// api.anthropic.com whichever cloud a binding used, so a grant written then may
// list only that, where the list is advisory (the ssh provider's "host"
// network) and the turn works. Such a grant is still accepted. A launch that is
// denied has made nothing, so it can be made again.
func (c Config) launchConfined(vars map[string]string, needs extension.SandboxNeeds, launch func(extension.SandboxNeeds) (extension.SandboxPlan, error)) (extension.SandboxPlan, error) {
	needs.Hosts = c.modelHosts(vars)
	plan, err := launch(needs)
	if cloudOf(vars) == "" || len(needs.Hosts) == 0 || !errors.Is(err, extension.ErrSandboxDenied) {
		return plan, err
	}
	needs.Hosts = []string{c.apiHost()}
	if old, oldErr := launch(needs); oldErr == nil {
		return old, nil
	}
	return plan, err // the refusal that names the host it calls
}

// askedCloud notes that the turn asked a cloud provider, when service
// (turnRecord.Service) is one, and reads the refusals that only claude's own
// name for the error tells: a model the account or region doesn't have, which
// comes as a 400 or a 404, and credentials claude couldn't load, which never
// reached the cloud. Those may be back in a moment (STS didn't answer), so a
// retry is worth it.
func (p *parsed) askedCloud(service, stdout string) {
	for _, name := range cloudEnvs {
		if name == service {
			p.Cloud = service
		}
	}
	if p.Cloud == "" || p.OK || p.Limited || p.Refusal != "" {
		return
	}
	switch apiErrorName(stdout) {
	case "model_not_found":
		p.Refusal, p.Permanent = modelprovider.NoModel, true
	case "cloud_credential_error":
		p.Refusal, p.Permanent = modelprovider.Auth, false
	}
}

// explain is a refusal in plain words (modelprovider.Explain). A cloud has no
// API key or sign-in to replace: it refuses a call for the permissions of the
// identity that made it, or for a model that the account or region doesn't have.
func explain(reason, detail, cloud string) (summary, remedy string) {
	if reason != modelprovider.Auth && reason != modelprovider.NoModel || cloud == "" {
		return modelprovider.Explain(reason, detail, "Set the key or token the binding gives claude again, or sign claude in again")
	}
	summary = cloud + " refused to run the model for this binding's credentials"
	if reason == modelprovider.NoModel {
		summary = cloud + " doesn't have the binding's model for this account and region"
	}
	switch cloud {
	case cloudEnvs[bedrockEnv]:
		remedy = "Make sure that the binding's AWS credentials work and their role or user allows bedrock:InvokeModel and bedrock:InvokeModelWithResponseStream on the model and its inference profile, that the account has access to the model in the Amazon Bedrock console, and that the binding's model is an ID offered in its AWS_REGION"
	case cloudEnvs[vertexEnv]:
		remedy = "Make sure that the binding's Google Cloud credentials work and their account has aiplatform.endpoints.predict on the project (the Vertex AI User role), that the project has access to the model in Vertex AI's Model Garden, and that the binding's model is offered in its CLOUD_ML_REGION"
	default:
		remedy = "Make sure that the binding's credentials have permission to call the model, that the account has access to the model, and that the binding names a model its region offers"
	}
	return summary, remedy + ". Then run the turn again."
}
