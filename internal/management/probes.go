package management

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/storage"
)

// Probes (POST /probes/{name}): an admin runs one of the read-only probes the
// host and its extensions offer setup sessions (extension.SetupProbe). Unlike
// a session's agent, an admin may give a probe that takes them secrets, by
// reference: whoever may apply a configuration may already send any secret
// anywhere.

// ProbeRun is one run an admin asks for: the probe's full name, its
// arguments, the scope a connection argument is used in, and the secrets it
// is given, name to reference.
type ProbeRun struct {
	Name          string
	Scope         domain.ID
	Args, Secrets map[string]string
}

type wireProbeRequest struct {
	Args    map[string]string `json:"args,omitempty" doc:"The probe's arguments, by name."`
	Secrets map[string]string `json:"secrets,omitempty" doc:"Secrets for a probe that takes them: a name the arguments use, to a reference such as stored:crm_token. Never a value."`
	ScopeID string            `json:"scope_id,omitempty" doc:"The scope a connection argument is used in, which must be granted the connection."`
}

type wireProbeResult struct {
	Command string          `json:"command,omitempty" doc:"The command the probe stands for."`
	Output  json.RawMessage `json:"output" doc:"What the probe found. Its shape is the probe's own."`
}

// maxProbeSecrets bounds the secrets one run is given.
const maxProbeSecrets = 32

func (s *Server) runProbe(c *call, in *wireProbeRequest) (int, *wireProbeResult, error) {
	if err := c.decode(); err != nil {
		return 0, nil, err
	}
	if s.o.Probe == nil {
		return 0, nil, noProbe()
	}
	if len(in.Secrets) > maxProbeSecrets {
		return 0, nil, fail(400, "malformed", "too many secrets")
	}
	for name, ref := range in.Secrets {
		// The reference may be a value somebody pasted, so it is never
		// repeated.
		if !config.ValidSecretName(name) || !config.ValidSecretRef(ref) {
			return 0, nil, fail(422, "not_a_reference", "secrets maps a secret's name to a reference such as stored:NAME, never to its value")
		}
	}
	res, err := s.o.Probe(c.ctx, ProbeRun{Name: c.params[0], Scope: domain.ID(in.ScopeID), Args: in.Args, Secrets: in.Secrets})
	var failed *extension.ProbeError
	switch {
	case errors.As(err, &failed):
		return 0, nil, probeFailure(failed)
	case errors.Is(err, storage.ErrNotFound):
		return 0, nil, noProbe()
	case err != nil:
		return 0, nil, err
	}
	out, err := json.Marshal(res.Output)
	if err != nil {
		return 0, nil, err
	}
	return 200, &wireProbeResult{Command: res.Command, Output: out}, nil
}

// probeFailure is a probe's own failure, with its own code: a 422 for
// arguments to change, and a 502 for what the probe found.
func probeFailure(e *extension.ProbeError) *apiError {
	code := e.Code
	if !refusalCode.MatchString(code) {
		code = extension.ProbeFailed
	}
	status := http.StatusBadGateway
	if code == extension.ProbeInvalidInput || code == extension.ProbeNeedsInput {
		status = http.StatusUnprocessableEntity
	}
	msg := strings.ToValidUTF8(e.Reason, "")
	if strings.TrimSpace(msg) == "" {
		msg = "the probe failed"
	}
	return fail(status, code, msg)
}

func noProbe() *apiError {
	return fail(404, "not_found", "no installed extension offers a probe of that name")
}
