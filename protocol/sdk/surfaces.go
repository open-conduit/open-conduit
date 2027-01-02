package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
	"github.com/open-conduit/open-conduit/storage"
)

// surface serves the host-to-extension methods 07-03 adapted.
func (s *Server) surface(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "validate":
		var p protocol.ValidateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		switch p.Kind {
		case protocol.ValidateResourceMode, protocol.ValidateResourceSandbox, protocol.ValidateResourceSite, protocol.ValidateExecutorMode, protocol.ValidateExecutorPlaybook, protocol.ValidateExecutorProbe, protocol.ValidateExecutorNeeds, protocol.ValidateExecutorFolder:
			return s.workspaceCheck(p)
		case protocol.ValidateSources:
			return s.entrySources(p)
		}
		var out protocol.ValidateResult
		if s.ext.Validate != nil {
			err := s.ext.Validate(ctx, p)
			if err != nil && extension.WithoutLater(err) == nil {
				// Only rules added later refuse it: the host says what comes
				// of that, with the rest of the answer.
				for _, d := range extension.ConfigDiagnostics(err) {
					out.LaterRefusals = append(out.LaterRefusals, protocol.ConfigDiagnostic{Path: d.Path, Code: d.Code, Message: d.Message})
				}
				err = nil
			}
			if err != nil {
				if protocol.ErrorCode(err) != "" {
					return nil, err
				}
				// The extension's own diagnostics (extension.ConfigError)
				// cross: fixed text that says which field is wrong and why.
				if len(extension.ConfigDiagnostics(err)) > 0 && p.Kind != protocol.ValidateBinding {
					return nil, err
				}
				if p.Kind == protocol.ValidateBinding {
					// The reason is what the operator reads.
					return nil, protocol.Errorf(protocol.CodeInvalid, err.Error())
				}
				return nil, protocol.Errorf(protocol.CodeInvalid, "invalid "+p.Kind+" config")
			}
		}
		if w, ok := s.ext.Executors[p.Type].(extension.ConfigWarner); ok && p.Kind == protocol.ValidateExecutor {
			out.Warnings = w.ConfigWarnings(p.Config)
			return out, nil
		}
		if w, ok := s.ext.Sandboxes[p.Type].(extension.ConfigWarner); ok && p.Kind == protocol.ValidateSandbox && p.Warnings {
			out.Warnings = w.ConfigWarnings(p.Config)
			return out, nil
		}
		if w, ok := s.ext.Sandboxes[p.Type].(extension.SandboxShortfaller); ok && p.Kind == protocol.ValidateSandbox && p.Needs != nil {
			return protocol.ValidateResult{Shortfall: w.SandboxShortfall(p.Config, p.Needs.Extension())}, nil
		}
		if s.ext.Describe != nil && (p.Kind == protocol.ValidateExtension || p.Kind == protocol.ValidateRoute) {
			out.Describe = s.ext.Describe(p)
		}
		if s.ext.WorkKinds != nil && p.Kind == protocol.ValidateRoute {
			out.WorkKinds = s.ext.WorkKinds(p)
		}
		if s.ext.Bindings != nil && p.Kind == protocol.ValidateExtension {
			out.Bindings = s.ext.Bindings(p)
		}
		if s.ext.References != nil && p.Kind == protocol.ValidateExtension {
			out.References = s.ext.References(p)
		}
		if t, ok := s.ext.EntryTypes[p.Type]; ok && t.Declared != nil && p.Kind == protocol.ValidateExtension {
			ops, err := t.Declared(p.Config)
			if err != nil {
				if len(extension.ConfigDiagnostics(err)) > 0 {
					return nil, err
				}
				return nil, protocol.Errorf(protocol.CodeInvalid, "invalid "+p.Kind+" config")
			}
			out.Operations = ops
		}
		if len(out.Describe) > 0 || len(out.WorkKinds) > 0 || len(out.Bindings) > 0 || len(out.References) > 0 || len(out.Operations) > 0 || len(out.LaterRefusals) > 0 {
			return out, nil
		}
		return struct{}{}, nil
	case "webhook.handle":
		var p protocol.WebhookHandleParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Webhooks == nil {
			return nil, notFound(method)
		}
		h, ok := s.ext.Webhooks(p.Path)
		if !ok {
			return protocol.WebhookHandleResult{Status: http.StatusNotFound}, nil
		}
		return serveWebhook(ctx, h, p), nil
	case "address.list":
		if s.ext.Addresses == nil {
			return nil, notFound(method)
		}
		as, err := s.ext.Addresses(ctx, s.host)
		if err != nil {
			return nil, err
		}
		return protocol.AddressListResult{Addresses: protocol.FromAddresses(as)}, nil
	case "address.reveal":
		var p protocol.AddressRevealParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.RevealAddress == nil {
			return nil, notFound(method)
		}
		path, err := s.ext.RevealAddress(ctx, s.host, p.Source, p.Name)
		if err != nil {
			return nil, err
		}
		return protocol.AddressRevealResult{Path: path}, nil
	case "choice.list":
		var p protocol.ChoiceListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Choices == nil {
			return nil, notFound(method)
		}
		l, err := s.ext.Choices(ctx, s.host, p.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromChoices(l), nil
	case "signin.start", "signin.complete", "signin.list", "signin.forget":
		return s.signIn(ctx, method, raw)
	case "provider.acquire":
		var p protocol.ProviderAcquireParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		var log bytes.Buffer
		a := extension.ResourceAcquisition{Owner: p.Owner.Extension(), Config: p.Config.Domain(), Request: extension.ResourceRequest{Mode: p.Mode, Params: p.Params.Domain(), Log: &log, Files: p.Files, Version: p.Version}, HostEnv: p.HostEnv, ReadOnly: p.ReadOnly}
		if p.Site != nil {
			a.Site = &site{conn: s.conn, typ: p.Type, id: p.Site.ID, call: p.Site.Call, store: p.Site.Store}
		}
		if p.Call != "" {
			a.Request.Step = func(step string) {
				// What the host shows meanwhile is no reason to fail.
				_ = s.conn.Call(ctx, "provider.step", protocol.ProviderStepParams{Type: p.Type, Call: p.Call, Step: step}, nil)
			}
			a.Status = s.ownerStatus(p.Call)
		}
		res, err := prov.Acquire(ctx, a)
		out := protocol.ResourceResult{Resource: protocol.FromResource(res), Log: log.String()}
		if err != nil {
			if !isSetup(err) {
				return nil, err
			}
			out.SetupFailed = true
		}
		return out, nil
	case "provider.lookup":
		var p protocol.ProviderLookupParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		res, err := prov.Lookup(ctx, p.Owner.Extension(), p.Ref)
		if err != nil {
			return nil, err
		}
		return protocol.ResourceResult{Resource: protocol.FromResource(res)}, nil
	case "provider.refresh":
		var p protocol.ProviderRefreshParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type].(extension.ResourceRefresher)
		if !ok {
			return nil, notFound(method)
		}
		r := extension.ResourceRefresh{Owner: p.Owner.Extension(), Config: p.Config.Domain(), HostEnv: p.HostEnv, Ref: p.Ref, Look: p.Look}
		if p.Site != nil {
			r.Site = &site{conn: s.conn, typ: p.Type, id: p.Site.ID, call: p.Site.Call}
		}
		v, err := prov.Refresh(ctx, r)
		if err != nil {
			return nil, err
		}
		return protocol.ResourceVersion(v), nil
	case "provider.read":
		var p protocol.ProviderReadParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type].(extension.ResourceReader)
		if !ok {
			return nil, notFound(method)
		}
		r := extension.ResourceRead{Owner: p.Owner.Extension(), Config: p.Config.Domain(), HostEnv: p.HostEnv, Version: p.Version, Files: p.Files}
		if p.Site != nil {
			r.Site = &site{conn: s.conn, typ: p.Type, id: p.Site.ID, call: p.Site.Call}
		}
		files, err := prov.ReadResource(ctx, r)
		if err != nil {
			return nil, err
		}
		return protocol.ProviderReadResult{Files: files}, nil
	case "provider.make", "provider.reach", "provider.remove":
		var p protocol.ProviderInstanceParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type].(extension.InstanceProvider)
		if !ok {
			return nil, notFound(method)
		}
		r := p.Extension()
		switch method {
		case "provider.make":
			made, err := prov.MakeInstance(ctx, r)
			if err != nil {
				return nil, err
			}
			return protocol.ProviderMakeResult(made), nil
		case "provider.reach":
			reach, err := prov.ReachInstance(ctx, r, p.Access)
			if err != nil {
				return nil, err
			}
			return protocol.ProviderReachResult(reach), nil
		}
		return struct{}{}, prov.RemoveInstance(ctx, r)
	case "provider.reconcile":
		var p protocol.ProviderReconcileParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		rep, err := prov.Reconcile(ctx, s.ownerStatus(p.Reconcile))
		if err != nil && len(rep.Lost)+len(rep.Gone)+len(rep.Unsettled) == 0 {
			return nil, err
		}
		out := protocol.FromReport(rep)
		out.Failed = err != nil
		return out, nil
	case "provider.sweep":
		var p protocol.ProviderReconcileParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type].(extension.ResourceSweeper)
		if !ok {
			return nil, notFound(method)
		}
		rep, err := prov.Sweep(ctx, s.ownerStatus(p.Reconcile))
		if err != nil {
			return nil, err
		}
		return protocol.FromSweepReport(rep), nil
	case "provider.unsaved":
		var p protocol.ProviderUnsavedParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Providers[p.Type].(extension.ResourceUnsavedReporter)
		if !ok {
			return nil, notFound(method)
		}
		found, err := prov.Unsaved(ctx)
		if err != nil {
			return nil, err
		}
		return protocol.FromUnsaved(found), nil
	case "sandbox_provider.plan":
		var p protocol.SandboxProviderPlanParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Sandboxes[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		policy := extension.SandboxPolicy{Config: p.Config.Domain(), Paths: p.Paths.Extension()}
		for _, h := range p.Held {
			policy.Held = append(policy.Held, h.Extension())
		}
		plan, err := prov.Plan(ctx, p.Owner.Extension(), policy, p.Needs.Extension(), p.Launch.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromSandboxPlan(plan), nil
	case "sandbox_provider.adopt":
		var p protocol.SandboxProviderAdoptParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Sandboxes[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		if err := prov.Adopt(ctx, p.Plan.Extension(), p.Parent, p.Root); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	case "container_provider.plan":
		var p protocol.ContainerProviderPlanParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		plan, err := prov.Plan(ctx, p.Owner.Extension(), extension.ContainerPolicy{Config: p.Config.Domain(), Paths: p.Paths.Extension(), Placement: p.Placement}, p.Needs.Extension(), p.Launch.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromContainerPlan(plan), nil
	case "container_provider.create":
		var p protocol.ContainerProviderCreateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		c, err := prov.Create(ctx, p.Plan.Extension(), p.Labels)
		if err != nil {
			return nil, err
		}
		return protocol.FromContainerCreated(c), nil
	case "container_provider.signal", "container_provider.stop", "container_provider.inspect", "container_provider.remove":
		var p protocol.ContainerProviderRefParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		ref := p.Ref.Extension()
		var err error
		switch method {
		case "container_provider.signal":
			err = prov.Signal(ctx, ref, p.Signal)
		case "container_provider.stop":
			err = prov.Stop(ctx, ref, time.Duration(p.GraceMillis)*time.Millisecond)
		case "container_provider.remove":
			err = prov.Remove(ctx, ref)
		default:
			st, err := prov.Inspect(ctx, ref)
			if err != nil {
				return nil, err
			}
			return protocol.FromContainerState(st), nil
		}
		if err != nil {
			return nil, err
		}
		return struct{}{}, nil
	case "container_provider.list":
		var p protocol.ContainerProviderListParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		states, err := prov.List(ctx, p.Owner.Extension())
		if err != nil {
			return nil, err
		}
		out := protocol.ContainerList{Containers: []protocol.ContainerState{}}
		for _, st := range states {
			out.Containers = append(out.Containers, protocol.FromContainerState(st))
		}
		return out, nil
	case "container_provider.forward":
		var p protocol.ContainerProviderForwardParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerForwarder)
		if !ok {
			return nil, notFound(method)
		}
		addr, err := prov.Forward(ctx, p.Config.Domain())
		if err != nil {
			return nil, err
		}
		return protocol.ContainerForward{Address: addr}, nil
	case "container_provider.deliver_forward":
		var p protocol.ContainerProviderDeliverForwardParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerForwardDeliverer)
		if !ok {
			return nil, notFound(method)
		}
		if err := prov.DeliverForward(ctx, p.Ref.Extension(), p.Material.Extension()); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	case "container_provider.collect":
		var p protocol.ContainerProviderRefParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerCollector)
		if !ok {
			return nil, notFound(method)
		}
		if err := prov.Collect(ctx, p.Ref.Extension()); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	case "container_provider.reattach":
		var p protocol.ContainerProviderReattachParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerReattacher)
		if !ok {
			return nil, notFound(method)
		}
		created, err := prov.Reattach(ctx, p.Ref.Extension(), p.Reattach())
		if err != nil {
			return nil, err
		}
		return protocol.FromContainerCreated(created), nil
	case "container_provider.place":
		var p protocol.ContainerProviderPlaceParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerPlacer)
		if !ok {
			return nil, notFound(method)
		}
		at, err := prov.Place(ctx, p.Owner.Extension(), extension.ContainerPolicy{Config: p.Config.Domain()}, p.Prefer)
		if err != nil {
			return nil, err
		}
		return protocol.FromPlacement(at), nil
	case "container_provider.site_run":
		var p protocol.ContainerProviderSiteRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerPlacer)
		if !ok {
			return nil, notFound(method)
		}
		res, err := prov.SiteRun(ctx, p.Placement, p.Command.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromSiteResult(res), nil
	case "container_provider.store_run":
		var p protocol.ContainerProviderStoreRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Containers[p.Type].(extension.ContainerStorer)
		if !ok {
			return nil, notFound(method)
		}
		res, err := prov.StoreRun(ctx, p.Placement, p.Command.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.FromStoreResult(res), nil
	case "backup_destination.write", "backup_destination.abort", "backup_destination.list", "backup_destination.files", "backup_destination.read", "backup_destination.stored", "backup_destination.delete":
		return s.backupDestination(ctx, method, raw)
	case "tunnel.run":
		var p protocol.TunnelRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		prov, ok := s.ext.Tunnels[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		// One tunnel.url at a time, each answered before the next, so the
		// host sees the URLs in the order the provider published them.
		var mu sync.Mutex
		publish := func(u string) {
			mu.Lock()
			defer mu.Unlock()
			_ = s.conn.Call(ctx, "tunnel.url", protocol.TunnelURLParams{Run: p.Run, URL: u}, nil)
		}
		if err := prov.Run(ctx, extension.TunnelRun{Addr: p.Addr, Config: p.Config.Domain()}, publish); err != nil {
			if errors.Is(err, extension.ErrTunnelConfig) {
				return nil, protocol.Errorf(protocol.CodeInvalid, err.Error())
			}
			return nil, err
		}
		return struct{}{}, nil
	case "credential.verify":
		var p protocol.CredentialVerifyParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		v, ok := s.ext.Verifiers[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		got, err := v.Verify(ctx, extension.CredentialCheck{Issuer: p.Issuer, Config: p.Config.Domain(), Token: p.Token})
		if err != nil {
			return nil, err
		}
		return protocol.CredentialVerifyResult{Subject: got.Subject, Name: got.Name, Groups: got.Groups, ExpiresAt: got.ExpiresAt.UTC().Format(time.RFC3339Nano)}, nil
	case "secret.serve":
		var p protocol.SecretServeParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		v, ok := s.ext.Secrets[p.Scheme]
		if !ok {
			return nil, notFound(method)
		}
		value, err := v.Serve(ctx, extension.SecretRequest{Scheme: p.Scheme, Reference: p.Reference})
		var refused *extension.SecretRefusal
		switch {
		case errors.As(err, &refused):
			return protocol.SecretServeResult{Code: refused.Code}, nil
		case err != nil:
			return nil, err
		case value == "":
			return protocol.SecretServeResult{Code: "empty"}, nil
		}
		return protocol.SecretServeResult{Value: value}, nil
	case "secret.store":
		var p protocol.SecretStoreParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		w, ok := s.ext.Secrets[p.Scheme].(extension.SecretWriter)
		if !ok {
			return nil, notFound(method)
		}
		ref, err := w.Store(ctx, extension.SecretWrite{Scheme: p.Scheme, Name: p.Name, Value: p.Value, Config: p.Config, Owner: p.Owner})
		var refused *extension.SecretRefusal
		switch {
		case errors.As(err, &refused):
			return protocol.SecretStoreResult{Code: refused.Code}, nil
		case err != nil:
			return nil, err
		case ref == "":
			return protocol.SecretStoreResult{Code: "no_reference"}, nil
		}
		return protocol.SecretStoreResult{Reference: ref}, nil
	case "secret.delete":
		var p protocol.SecretDeleteParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		w, ok := s.ext.Secrets[p.Scheme].(extension.SecretWriter)
		if !ok {
			return nil, notFound(method)
		}
		err := w.Delete(ctx, extension.SecretDelete{Scheme: p.Scheme, Reference: p.Reference, Owner: p.Owner})
		var refused *extension.SecretRefusal
		switch {
		case errors.As(err, &refused):
			return protocol.SecretDeleteResult{Code: refused.Code}, nil
		case err != nil:
			return nil, err
		}
		return protocol.SecretDeleteResult{}, nil
	case "telemetry.export":
		var p protocol.TelemetryExportParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Exporter == nil {
			return nil, notFound(method)
		}
		return struct{}{}, s.ext.Exporter.Export(ctx, protocol.ToRecords(p.Records))
	case "telemetry.metrics":
		var p protocol.TelemetryMetricsParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Metrics == nil {
			return nil, notFound(method)
		}
		return struct{}{}, s.ext.Metrics.ExportMetrics(ctx, p.Metrics)
	case "telemetry.traces":
		var p protocol.TelemetryTracesParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Traces == nil {
			return nil, notFound(method)
		}
		return struct{}{}, s.ext.Traces.ExportSpans(ctx, p.Spans)
	case "run.environment":
		var p protocol.RunEnvironmentParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		req := extension.RunEnvironmentRequest{Owner: p.Owner.Extension(), Connection: p.Connection, Binding: p.Binding, Resource: p.Resource.Extension(), Operations: p.Operations, Access: p.Access, FilesDir: p.FilesDir}
		if s.ext.RunLayer != nil {
			layer, err := s.ext.RunLayer(ctx, s.host, req)
			if err != nil {
				return nil, err
			}
			return protocol.RunEnvironmentResult{Env: layer.Env, Files: layer.Files}, nil
		}
		if s.ext.RunEnvironment == nil {
			return nil, notFound(method)
		}
		env, err := s.ext.RunEnvironment(ctx, s.host, req)
		if err != nil {
			return nil, err
		}
		return protocol.RunEnvironmentResult{Env: env}, nil
	case "work.annotate":
		var p protocol.WorkAnnotateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Annotate == nil {
			return nil, notFound(method)
		}
		lines, err := s.ext.Annotate(ctx, s.host, p.Work.Domain())
		if err != nil {
			return nil, err
		}
		return protocol.WorkAnnotateResult{Annotations: lines}, nil
	case "work.actions":
		var p protocol.WorkActionsParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Actions == nil {
			return nil, notFound(method)
		}
		actions, err := s.ext.Actions(ctx, s.host, p.Target.Extension())
		if err != nil {
			return nil, err
		}
		out := protocol.WorkActionsResult{}
		for _, a := range actions {
			out.Actions = append(out.Actions, protocol.FromAction(a))
		}
		return out, nil
	case "work.requests":
		var p protocol.WorkRequestsParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Requests == nil {
			return nil, notFound(method)
		}
		requests, err := s.ext.Requests(ctx, s.host, p.Target.Extension())
		if err != nil {
			return nil, err
		}
		out := protocol.WorkRequestsResult{}
		for _, r := range requests {
			out.Requests = append(out.Requests, protocol.FromRequest(r))
		}
		return out, nil
	case "view.render":
		var p protocol.ViewRenderParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Panels == nil {
			return nil, notFound(method)
		}
		panels, err := s.ext.Panels(ctx, s.host, p.Target.Extension())
		if err != nil {
			return nil, err
		}
		return protocol.ViewRenderResult{Panels: protocol.FromPanels(panels)}, nil
	case "config.candidate":
		var p protocol.ConfigCandidateParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.ConfigCandidate == nil {
			return nil, notFound(method)
		}
		c, err := s.ext.ConfigCandidate(ctx, s.host, p.Work.Domain())
		if errors.Is(err, storage.ErrNotFound) {
			return protocol.ConfigCandidateResult{}, nil
		}
		if err != nil {
			return nil, err
		}
		return protocol.FromCandidate(c), nil
	case "work.act":
		var p protocol.WorkActParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		if s.ext.Act == nil {
			return nil, notFound(method)
		}
		plan, err := s.ext.Act(ctx, s.host, extension.ActionCall{Target: p.Target.Extension(), Action: p.Action, Input: p.Input, Opening: p.Opening, Caller: extension.Caller{Kind: p.Caller.Kind, ID: p.Caller.ID}})
		if err != nil {
			return nil, err
		}
		return protocol.WorkActResult{Event: protocol.FromEvent(plan.Event), Message: plan.Message}, nil
	case "probe.serve":
		var p protocol.ProbeRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		for _, probe := range s.ext.Probes {
			if probe.Name != p.Name {
				continue
			}
			if c := p.Connection; c != nil {
				ctx = extension.WithProbeConnection(ctx, extension.ProbeConnection{ID: c.ID, Type: c.Type, Config: c.Config, Secrets: c.Secrets,
					Secret: func(ctx context.Context, name string) (string, error) {
						var out protocol.SecretResolveResult
						err := s.conn.Call(ctx, "secret.resolve", protocol.SecretResolveParams{ScopeID: p.ScopeID, Connection: c.ID, ProbeGrant: p.Grant, Names: []string{name}}, &out)
						if err != nil {
							return "", err
						}
						return out.Values[name], nil
					}})
			}
			if len(p.Secrets) > 0 {
				ctx = extension.WithProbeSecrets(ctx, extension.ProbeSecrets{Names: p.Secrets,
					Secret: func(ctx context.Context, name string) (string, error) {
						var out protocol.SecretResolveResult
						if err := s.conn.Call(ctx, "secret.resolve", protocol.SecretResolveParams{ScopeID: p.ScopeID, ProbeGrant: p.Grant, Names: []string{name}}, &out); err != nil {
							return "", err
						}
						return out.Values[name], nil
					}})
			}
			res, err := probe.Run(ctx, p.Args)
			if err != nil {
				// A probe that ran and failed answers its reason, which
				// must be fixed and secret-free (extension.SetupProbe).
				return protocol.ProbeRunResult{Error: err.Error(), Code: extension.ProbeCode(err)}, nil
			}
			out, err := json.Marshal(res.Output)
			if err != nil {
				return nil, err
			}
			return protocol.ProbeRunResult{Command: res.Command, Output: out}, nil
		}
		return nil, notFound(method)
	case "setup.run":
		var p protocol.SetupRunParams
		if err := jsonrpc.Params(raw, &p); err != nil {
			return nil, err
		}
		setup, ok := s.ext.Setups[p.Type]
		if !ok {
			return nil, notFound(method)
		}
		res, err := setup.Setup(ctx, &setupHost{conn: s.conn, p: p, ctx: ctx}, p.Args)
		if err != nil {
			return nil, setupRefusal(err)
		}
		return protocol.SetupRunResult{Connections: res.Connections, Scope: res.Scope, Summary: res.Summary, Next: res.Next}, nil
	}
	return nil, notFound(method)
}

func isSetup(err error) bool { return errors.Is(err, extension.ErrResourceSetup) }

// setupRefusal is a setup flow's error as it crosses, as the TypeScript
// SDK's SetupUsageError and SetupNoInput cross: a usage error
// (extension.ErrSetupUsage) as invalid, and a question the host can't ask
// (extension.ErrSetupNoInput) as unsupported, each with the flow's text,
// which it writes for the operator. An authored error crosses as itself,
// and anything else as Encode makes it.
func setupRefusal(err error) error {
	if protocol.ErrorCode(err) != "" {
		return err
	}
	switch {
	case errors.Is(err, extension.ErrSetupUsage):
		return protocol.Errorf(protocol.CodeInvalid, strings.TrimPrefix(err.Error(), extension.ErrSetupUsage.Error()+": "))
	case errors.Is(err, extension.ErrSetupNoInput):
		return protocol.Errorf(protocol.CodeUnsupported, err.Error())
	}
	return err
}

// recorder is the minimal http.ResponseWriter a webhook handler writes to.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}

func serveWebhook(ctx context.Context, h http.Handler, p protocol.WebhookHandleParams) protocol.WebhookHandleResult {
	u := &url.URL{Path: p.Path, RawQuery: p.Query}
	if !p.ReceivedAt.IsZero() {
		ctx = extension.WithWebhookReceipt(ctx, extension.WebhookReceipt{ReceivedAt: p.ReceivedAt.UTC(), ForwardID: p.ForwardID})
	}
	req, err := http.NewRequestWithContext(ctx, p.Method, u.String(), io.NopCloser(bytes.NewReader(p.Body)))
	if err != nil {
		return protocol.WebhookHandleResult{Status: http.StatusBadRequest}
	}
	req.Header = http.Header(p.Header)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.ContentLength = int64(len(p.Body))
	rec := &recorder{header: http.Header{}}
	h.ServeHTTP(rec, req)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return protocol.WebhookHandleResult{Status: rec.status, Header: rec.header, Body: rec.body.Bytes()}
}

// setupHost is extension.SetupHost over the setup.* callbacks of one run.
type setupHost struct {
	conn *jsonrpc.Conn
	p    protocol.SetupRunParams
	ctx  context.Context
}

func (h *setupHost) Printf(format string, args ...any) {
	_ = h.conn.Call(h.ctx, "setup.print", protocol.SetupPrintParams{Run: h.p.Run, Text: fmt.Sprintf(format, args...)}, nil)
}
func (h *setupHost) Prompt(question string, p extension.Prompt) (string, error) {
	var out protocol.SetupAnswer
	if err := h.conn.Call(h.ctx, "setup.prompt", protocol.SetupPromptParams{Run: h.p.Run, Question: question, Default: p.Default, Secret: p.Secret}, &out); err != nil {
		if protocol.ErrorCode(err) == protocol.CodeUnsupported {
			return "", extension.ErrSetupNoInput
		}
		return "", err
	}
	return out.Value, nil
}
func (h *setupHost) Choose(question string, options []string) (int, error) {
	var out protocol.SetupAnswer
	if err := h.conn.Call(h.ctx, "setup.choose", protocol.SetupChooseParams{Run: h.p.Run, Question: question, Options: options}, &out); err != nil {
		if protocol.ErrorCode(err) == protocol.CodeUnsupported {
			return 0, extension.ErrSetupNoInput
		}
		return 0, err
	}
	return out.Index, nil
}
func (h *setupHost) OpenURL(u string) error {
	return noInput(h.conn.Call(h.ctx, "setup.open_url", protocol.SetupURLParams{Run: h.p.Run, URL: u}, nil))
}

// noInput is a setup.* callback's answer with the host's unsupported (no
// interactive operator to open or run anything for) as
// extension.ErrSetupNoInput, as the Prompt and Choose answers have it.
func noInput(err error) error {
	var pe *protocol.Error
	if !errors.As(err, &pe) || pe.Code != protocol.CodeUnsupported {
		return err
	}
	if pe.Message == "" || pe.Message == extension.ErrSetupNoInput.Error() {
		return extension.ErrSetupNoInput
	}
	return fmt.Errorf("%w: %s", extension.ErrSetupNoInput, pe.Message)
}
func (h *setupHost) StoreSecret(name, value string) (string, error) {
	var out protocol.SetupAnswer
	err := h.conn.Call(h.ctx, "setup.store_secret", protocol.SetupSecretParams{Run: h.p.Run, Name: name, Value: value}, &out)
	return out.Value, err
}
func (h *setupHost) LookPath(name string) (string, bool) {
	var out protocol.SetupAnswer
	if err := h.conn.Call(h.ctx, "setup.look_path", protocol.SetupLookPathParams{Run: h.p.Run, Name: name}, &out); err != nil {
		return "", false
	}
	return out.Value, out.Found
}
func (h *setupHost) Run(ctx context.Context, dir, name string, args ...string) error {
	return noInput(h.conn.Call(ctx, "setup.run_command", protocol.SetupCommandParams{Run: h.p.Run, Dir: dir, Name: name, Args: args}, nil))
}
func (h *setupHost) Config() []byte   { return h.p.Config }
func (h *setupHost) Cwd() string      { return h.p.Cwd }
func (h *setupHost) StateDir() string { return h.p.StateDir }
func (h *setupHost) DryRun() bool     { return h.p.DryRun }

var _ extension.SetupHost = (*setupHost)(nil)

// workspaceCheck answers the validate kinds a resource provider or executor
// answers through its optional interfaces: the mode a resource config names
// (extension.ResourceModeDefaulter), whether a sandboxed binding may use it
// (extension.ResourceSandboxChecker) and the mode a binding config makes an
// executor request (extension.ResourceModer), and the playbook a binding
// config starts its turns on (extension.PlaybookNamer), the command that
// shows the executor is installed (extension.VersionProber), what every
// confined launch of a binding config needs (extension.LaunchNeeder), and a binding config
// adapted to the included folder it comes from (extension.FolderConfigurer).
// A type that doesn't implement the interface names no mode, passes the
// sandbox check and keeps its config, as a first-party registration without
// the hook does.
func (s *Server) workspaceCheck(p protocol.ValidateParams) (any, error) {
	switch p.Kind {
	case protocol.ValidateResourceMode:
		if d, ok := s.ext.Providers[p.Type].(extension.ResourceModeDefaulter); ok {
			return protocol.ValidateResult{Mode: d.ModeDefault(p.Config)}, nil
		}
	case protocol.ValidateResourceSandbox:
		if c, ok := s.ext.Providers[p.Type].(extension.ResourceSandboxChecker); ok {
			if err := c.SandboxWorkspace(p.Config, p.Mode); err != nil {
				// The reason is what the operator reads.
				return nil, protocol.Errorf(protocol.CodeInvalid, err.Error())
			}
		}
	case protocol.ValidateResourceSite:
		if u, ok := s.ext.Providers[p.Type].(extension.ResourceSiteUser); ok {
			return protocol.ValidateResult{Site: u.NeedsSite(p.Config)}, nil
		}
	case protocol.ValidateExecutorMode:
		if m, ok := s.ext.Executors[p.Type].(extension.ResourceModer); ok {
			return protocol.ValidateResult{Mode: m.ResourceMode(p.Config)}, nil
		}
	case protocol.ValidateExecutorPlaybook:
		if n, ok := s.ext.Executors[p.Type].(extension.PlaybookNamer); ok {
			return protocol.ValidateResult{Playbook: n.Playbook(p.Config)}, nil
		}
	case protocol.ValidateExecutorProbe:
		if v, ok := s.ext.Executors[p.Type].(extension.VersionProber); ok {
			if argv, env := v.VersionProbe(p.Config); len(argv) > 0 {
				return protocol.ValidateResult{Probe: &protocol.Probe{Argv: argv, Env: env}}, nil
			}
		}
	case protocol.ValidateExecutorNeeds:
		if n, ok := s.ext.Executors[p.Type].(extension.LaunchNeeder); ok {
			if needs := protocol.FromSandboxNeeds(extension.LaunchNeedsOf(n, p.Config, p.PassEnv)); !needs.Empty() {
				return protocol.ValidateResult{Needs: &needs}, nil
			}
		}
	case protocol.ValidateExecutorFolder:
		f, ok := s.ext.Executors[p.Type].(extension.FolderConfigurer)
		if !ok {
			return protocol.ValidateResult{Config: p.Config}, nil
		}
		config, err := f.FolderConfig(p.Config, p.Folder, p.Resource)
		if err != nil {
			return nil, protocol.Errorf(protocol.CodeInvalid, "invalid executor config")
		}
		return protocol.ValidateResult{Config: config}, nil
	}
	return protocol.ValidateResult{}, nil
}

// entrySources answers which sources configure would declare for an entry
// (Extension.EntrySources).
func (s *Server) entrySources(p protocol.ValidateParams) (any, error) {
	fn := s.ext.Sources[p.Type]
	if fn == nil || p.Entry == nil || p.Entry.Type != p.Type {
		return nil, protocol.Errorf(protocol.CodeInvalid, "no sources for this entry")
	}
	sources, err := fn(*p.Entry)
	if err != nil {
		if protocol.ErrorCode(err) != "" {
			return nil, err
		}
		return nil, protocol.Errorf(protocol.CodeInvalid, "invalid "+p.Type+" entry")
	}
	return protocol.ValidateResult{Sources: sources}, nil
}

// ownerStatus reads an owner's durable status from the host while the call
// it named id runs (extension.ResourceStatusFunc).
func (s *Server) ownerStatus(id string) extension.ResourceStatusFunc {
	return func(ctx context.Context, o extension.ResourceOwner) (extension.ResourceOwnerStatus, error) {
		var out protocol.OwnerStatus
		err := s.conn.Call(ctx, "provider.owner_status", protocol.OwnerStatusParams{Reconcile: id, Owner: protocol.FromOwner(o)}, &out)
		return out.Extension(), err
	}
}
