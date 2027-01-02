package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/storage"
)

const (
	// resourceTools is the name the host registers its own operations on
	// resources under, which no package may take (takenNames).
	resourceTools = "resource"
	// refreshSchema is extension.RefreshResource's output.
	refreshSchema = "core.resource.refresh.v1"
	// refreshTimeout bounds a refresh, which outlives the call that asked for
	// it: a client gives up sooner than a slow fetch may take.
	refreshTimeout = 5 * time.Minute
)

// ResourceOperations and PlanOperations are the operations the host serves
// itself besides the toolbelt's builtins, to be read and never called.
func ResourceOperations() []extension.Operation { return (*daemon)(nil).resourceOperations() }
func PlanOperations() []extension.Operation     { return (*daemon)(nil).planOperations(nil) }

// resourceOperations are the host's operations on the resource a binding
// grants. The host serves them rather than the resource's provider because
// what they change, the version a Work is at, is the host's record. They are
// registered as an extension's are, so they need no client of their own, and
// a gate may hold them.
func (d *daemon) resourceOperations() []extension.Operation {
	return []extension.Operation{{
		Name:     extension.RefreshResource,
		Summary:  "Find the latest version of this Work's resource, such as its repository, and move to it once its files hold it.",
		Input:    extension.InputSchema[struct{}](),
		Wants:    "look for a newer version of its resource",
		Guidance: refreshGuidance,
		Handler:  d.refreshResource,
	}, {
		Name:         extension.AcquireResource,
		Summary:      "Have a resource you are granted made, and be told how to reach it. With no input, have this Work's workspace made: the turn ends, and the run starts again in it.",
		Input:        extension.InputSchema[acquireInput](),
		Wants:        "have a resource it is granted made",
		Guidance:     acquireGuidance,
		Wait:         d.acquireResource,
		SecretOutput: []string{"secrets"},
	}}
}

const refreshGuidance = "## Get the latest version (`resource.refresh`)\n\n" +
	"Your Work is at one version of its resource (for a repository, a commit of its base branch), and stays there from turn to turn, so that what you worked out earlier still holds. " +
	"Call `resource.refresh` when you need what has changed upstream since.\n\n" +
	"It never changes your files or your branch. When there is a newer version it answers with `latest`, and `next` says how to bring it in. Do that, then call it again, and your Work moves to it. " +
	"The answer's `version` is where your Work is now. `was`, when it is there, is where it was before: look at what changed between the two before you rely on what you read earlier."

// refreshed is extension.RefreshResource's answer.
type refreshed struct {
	// Version is the version the Work is at now, and Was the one it was at
	// before, when this call moved it.
	Version string `json:"version,omitempty"`
	Was     string `json:"was,omitempty"`
	// Latest is the newest version upstream, absent when it couldn't be
	// looked for, and Next what the agent has to do about it.
	Latest string `json:"latest,omitempty"`
	Next   string `json:"next,omitempty"`
}

// refreshResource serves extension.RefreshResource (B12): the resource's
// provider says which version the Work's resource holds and which is the
// newest, and the Work moves to the one it holds. So the version never gets
// ahead of the files the run is working from. A Work with no resource made has
// no files to wait for, and moves to the newest at once.
func (d *daemon) refreshResource(ctx context.Context, a extension.Authority, in domain.Payload) (domain.Payload, error) {
	if err := noInput(extension.RefreshResource, in); err != nil {
		return domain.Payload{}, err
	}
	unsupported := &extension.OperationError{Code: "refresh_unsupported", Message: "this run's resource has no versions that can be refreshed"}
	if a.Resource == nil {
		return domain.Payload{}, &extension.OperationError{Code: "no_resource", Message: "this run's binding gives it no resource, so there is nothing to refresh"}
	}
	of := *a.Resource
	provider, ok := d.resources.providers.all()[of.Provider].(extension.ResourceRefresher)
	if !ok {
		return domain.Payload{}, unsupported
	}
	// The provider finishes what it started, and the Work's record follows,
	// when the caller has stopped waiting: asked again, it answers at once.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()

	var state runtime.AttemptState
	var had runtime.WorkResource
	var known string
	if err := storage.View(ctx, d.coord, d.now(), func(tx storage.Tx) (err error) {
		if state, err = runtime.AttemptStateInTx(tx, a.ExecutionID); err != nil {
			return err
		}
		if had, err = runtime.WorkResourceInTx(tx, a.WorkID, of); err != nil {
			return err
		}
		known, err = runtime.KnownLatestInTx(tx, a.WorkID, of)
		return err
	}); err != nil {
		return domain.Payload{}, err
	}
	ref := had.Ref
	desc, err := d.configs.Resource(state)
	if err != nil {
		return domain.Payload{}, err
	}
	if desc == nil || desc.Provider != of.Provider {
		return domain.Payload{}, unsupported
	}
	req := extension.ResourceRefresh{Owner: extension.ResourceOwner{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID},
		Config: domain.Payload{Schema: ResourceConfigSchema, Data: append([]byte(nil), of.Config...)}, HostEnv: resourceEnv(desc.PassEnv, os.LookupEnv), Ref: ref}
	v, err := provider.Refresh(ctx, req)
	if ref != "" && errors.Is(err, extension.ErrResourceNotFound) {
		// The one the Work last had was another execution's own, or is gone.
		req.Ref = ""
		v, err = provider.Refresh(ctx, req)
	}
	if err == nil {
		err = errors.Join(extension.CheckSnapshot(v.Snapshot), extension.CheckSnapshot(v.Latest))
	}
	var refused *extension.OperationError
	if errors.As(err, &refused) && ref == "" && known != "" {
		// The provider can look only from where the run is, which it can do
		// only as one starts. What it found then is the newest it knows.
		v, err = extension.ResourceVersion{Snapshot: known, Latest: known}, nil
	}
	switch {
	case errors.As(err, &refused):
		return domain.Payload{}, refused
	case errors.Is(err, extension.ErrUnsupported):
		return domain.Payload{}, unsupported
	case err != nil:
		d.log.Warn("a resource couldn't be refreshed", "provider", of.Provider, "work", a.WorkID, "error", err.Error())
		return domain.Payload{}, &extension.OperationError{Code: "refresh_failed", Message: "the resource couldn't be refreshed, and nothing was changed; try again"}
	}

	out := refreshed{Version: v.Snapshot, Latest: v.Latest, Next: clipText(v.Next, extension.MaxResourceNext)}
	if v.Snapshot == "" {
		// The provider can't tell what the files hold, so the Work stays put.
		out.Version = of.Snapshot
	} else if err := d.coord.Transact(ctx, storage.Guard{Now: d.now(), Lease: &a.Lease}, func(tx storage.Tx) (err error) {
		out.Was, err = runtime.RefreshedResourceInTx(tx, a.WorkID, of, v.Snapshot, v.Latest)
		return err
	}); err != nil {
		return domain.Payload{}, err
	}
	if v.Latest != "" && v.Latest != v.Snapshot {
		if out.Next != "" {
			out.Next += " "
		}
		out.Next += "Then call `" + extension.RefreshResource + "` again, so that your Work moves to it."
	}
	d.observeRefresh(ctx, a, out)
	data, err := json.Marshal(out)
	return domain.Payload{Schema: refreshSchema, Data: data}, err
}

// clipText is s cut to at most n bytes, on a character's edge.
func clipText(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return string(bytes.ToValidUTF8([]byte(s), nil))
}

// observeRefresh records what a refresh found: the Work moved, was already at
// the latest version, is behind it, or the latest is unknown.
func (d *daemon) observeRefresh(ctx context.Context, a extension.Authority, out refreshed) {
	result := "latest"
	switch {
	case out.Was != "":
		result = "moved"
	case out.Latest == "":
		result = "unknown"
	case out.Latest != out.Version:
		result = "behind"
	}
	d.observeResource(ctx, observability.Record{Name: "resource.refreshed", From: out.Was, To: out.Version,
		Correlation: observability.Correlation{ScopeID: a.ScopeID, WorkID: a.WorkID, ExecutionID: a.ExecutionID, EventID: a.TriggerID},
		Attributes:  map[string]string{"resource.provider": a.Resource.Provider, "resource.result": result}})
}
