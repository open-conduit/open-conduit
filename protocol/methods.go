package protocol

// Direction says which side sends a method's requests.
type Direction string

const (
	// HostToExtension methods are served by the extension process.
	HostToExtension Direction = "host_to_extension"
	// ExtensionToHost methods are served by the host and scoped by it to
	// the extension's manifest name, configured scopes and authority.
	ExtensionToHost Direction = "extension_to_host"
	// Both is the cancellation notification, which either side may send.
	Both Direction = "both"
)

// Lane says which capacity an extension serves a host request from.
type Lane int

const (
	// LaneBounded requests share MaxInflight.
	LaneBounded Lane = iota
	// LaneHeld requests stay open for the life of something the host already
	// bounds (executor.wait, one per running attempt), so they take no slot:
	// the number of running attempts is not capped by the transport.
	LaneHeld
	// LaneControl requests prove or change an attempt's state. They have
	// MaxControlInflight reserved, and use MaxInflight beyond it.
	LaneControl
)

// LaneOf is the lane an extension serves a host request in. Only
// host-to-extension methods have one, so a peer can't claim a lane on the
// host by naming a method.
func LaneOf(method string) Lane {
	m, ok := Lookup(method)
	if !ok || m.Direction != HostToExtension {
		return LaneBounded
	}
	return m.Lane
}

// Method is one wire method of protocol version 1.
type Method struct {
	Name      string
	Direction Direction
	// Lane is the capacity the extension serves the method from.
	Lane Lane
	// Notification methods carry no id and get no response.
	Notification bool
	// InTransaction methods are called by the host while it holds a
	// coordination transaction. They must be pure and deterministic, are
	// bounded by InTransactionDeadlineMillis, and may make no callback: the
	// host holds any callback until the method ends, so one the method
	// waits on runs out its deadline and both are refused with
	// CodeReentrant. A callback from another handler that merely overlaps
	// it is served once it is answered. A timeout or transport failure
	// aborts that transaction with a retryable error.
	InTransaction bool
	// Provides names the manifest entry that enables the method ("" for
	// lifecycle methods every extension serves or may call).
	Provides string
	// Permission names the manifest permission the method also needs (""
	// for none): without it the host neither serves nor calls the method.
	Permission string
	// Contract names the public in-process surface the method carries:
	// Go symbols of packages extension, storage and observability, or a
	// host composition hook (prefixed "host:") the daemon drives for
	// in-process extensions today.
	Contract []string
}

// Methods is the protocol version 1 catalogue.
var Methods = []Method{
	// Lifecycle.
	{Name: "initialize", Direction: HostToExtension, Contract: []string{"extension.Registration.Version", "extension.Executor.Capabilities (manifest executors[].capabilities)", "extension.InteractiveLauncher.LaunchNames (manifest executors[].launch_names)", "extension.Registration.Name", "extension.Registration.EventTypes"}},
	{Name: "configure", Direction: HostToExtension, Contract: []string{"host:config apply (register<Extension> on OnApply)", "extension.Source", "host:webhook routes"}},
	{Name: "validate", Direction: HostToExtension, Contract: []string{"host:config.Registry validators (connection, extension, route, resource, executor, sandbox, container, tunnel config)", "extension.ResourceModeDefaulter.ModeDefault", "extension.ResourceSandboxChecker.SandboxWorkspace", "extension.ResourceModer.ResourceMode", "extension.PlaybookNamer.Playbook", "extension.VersionProber.VersionProbe", "extension.LaunchNeeder.LaunchNeeds", "extension.PassedEnvLaunchNeeder.LaunchNeedsPassing", "extension.FolderConfigurer.FolderConfig", "inproc.ConfigType.Binding", "inproc.ConfigType.Sources", "extension.RouteBinding", "extension.EntryOperationDecl"}},
	{Name: "shutdown", Direction: HostToExtension, Contract: []string{"observability.Exporter.Shutdown", "host:daemon stop"}},
	{Name: "$/cancel", Direction: Both, Notification: true, Contract: []string{"context.Context cancellation"}},

	// Ingress: push, reconcile and extension-owned receivers.
	{Name: "ingress.push", Direction: HostToExtension, Provides: "extensions.ingress", Contract: []string{"extension.Ingress.Push", "extension.Ingress.Spec"}},
	{Name: "ingress.reconcile", Direction: HostToExtension, Provides: "extensions.ingress", Contract: []string{"extension.Ingress.Reconcile"}},
	{Name: "webhook.handle", Direction: HostToExtension, Provides: "webhooks", Contract: []string{"host:<extension>.WebhookHandler (verify, then push)"}},
	{Name: "address.list", Direction: HostToExtension, Provides: "addresses", Contract: []string{"extension.AddressProvider.DeliveryAddresses", "extension.DeliveryAddress", "extension.AddressSender"}},
	{Name: "address.reveal", Direction: HostToExtension, Provides: "addresses", Contract: []string{"extension.AddressRevealer.RevealAddress"}},
	{Name: "ingress.deliver", Direction: ExtensionToHost, Provides: "extensions.ingress", Contract: []string{"host:push func (runtime Ingress.Push, acknowledged after durable acceptance)"}},

	// What an entry's config can name in the outside service.
	{Name: "choice.list", Direction: HostToExtension, Provides: "extensions.choices", Contract: []string{"extension.ChoiceProvider.Choices", "extension.ChoiceQuery", "extension.ChoiceList", "extension.Choice"}},

	// Routing and work kinds.
	{Name: "route.match", Direction: HostToExtension, Provides: "routes", Contract: []string{"extension.RouteHandler.Match"}},
	{Name: "route.samples", Direction: HostToExtension, Provides: "routes.samples", Contract: []string{"extension.RouteSampler.Samples"}},
	{Name: "work_kind.trigger", Direction: HostToExtension, Provides: "work_kinds", InTransaction: true, Contract: []string{"host:runtime.WorkKindPolicy.Trigger"}},
	{Name: "recurrence.next", Direction: HostToExtension, Provides: "recurrences", InTransaction: true, Contract: []string{"host:runtime.RecurrenceFunc"}},

	// Toolbelt operations registered by the extension.
	{Name: "operation.call", Direction: HostToExtension, Provides: "operations", Contract: []string{"extension.Operation.Handler", "extension.OperationError", "extension.CallRequestID", "extension.Registration.EntryHandler", "extension.EntryCall"}},
	{Name: "operation.wait", Direction: HostToExtension, Provides: "operations.wait", Contract: []string{"extension.Operation.Wait", "extension.WaitPlan", "extension.Dependency", "extension.Registration.EntryWaitHandler"}},
	{Name: "operation.emit", Direction: HostToExtension, Provides: "operations.emit", Contract: []string{"extension.Operation.Emit", "extension.EmitPlan"}},
	{Name: "emit.commit", Direction: HostToExtension, Provides: "operations.commit", InTransaction: true, Contract: []string{"extension.EmitPlan.Commit", "extension.Emitted", "extension.EmitCommit"}},
	{Name: "wait.progress", Direction: ExtensionToHost, Provides: "operations.wait", Contract: []string{"host:runtime.SetWaitProgressInTx", "host:inproc.Host.WaitProgress"}},
	{Name: "work.admit", Direction: HostToExtension, Provides: "start_gate", Permission: PermissionStartGate, Contract: []string{"extension.Registration.StartGate", "extension.StartGate", "extension.StartCall", "extension.StartHold"}},
	{Name: "work.settle_hold", Direction: ExtensionToHost, Permission: PermissionStartGate, Contract: []string{"inproc.Host.SettleHold"}},
	{Name: "operation.gate", Direction: HostToExtension, Provides: "operation_gate", Permission: PermissionOperationGate, Contract: []string{"extension.Registration.Gate", "extension.Gate", "extension.GateCall", "extension.GateRefusal"}},
	{Name: "dependency.filter", Direction: HostToExtension, Provides: "dependency_filter", InTransaction: true, Contract: []string{"extension.Registration.DependencyFilter"}},
	{Name: "event.render", Direction: HostToExtension, Provides: "render", Contract: []string{"host:renderEvents chain (<extension>.RenderEvent)"}},
	{Name: "event.describe", Direction: HostToExtension, Provides: "describe_events", Contract: []string{"extension.EventDescriber.DescribeEvents", "extension.EventDescription"}},
	{Name: "event.render_owned", Direction: ExtensionToHost, Provides: "executors", Contract: []string{"extension.RunRequest.Render"}},
	{Name: "target.resolve", Direction: HostToExtension, Provides: "targets", Contract: []string{"inproc.Targeter.Targets"}},
	{Name: "wait.target", Direction: ExtensionToHost, Provides: "operations.wait", Contract: []string{"inproc.Host.WaitTarget"}},
	{Name: "scope.authorize", Direction: ExtensionToHost, Contract: []string{"inproc.Host.Authorize"}},
	{Name: "segment.ended", Direction: HostToExtension, Provides: "segment_end", Contract: []string{"inproc.SegmentEnder.SegmentEnded"}},
	{Name: "work.erased", Direction: HostToExtension, Provides: "work_erased", Contract: []string{"extension.WorkEraser.EraseWork", "extension.WorkErasure"}},

	// Executors.
	{Name: "executor.run", Direction: HostToExtension, Provides: "executors", Contract: []string{"extension.Executor.Run", "extension.RunRequest", "extension.ExecutionContext"}},
	{Name: "executor.wait", Direction: HostToExtension, Lane: LaneHeld, Provides: "executors", Contract: []string{"extension.RunHandle.Wait", "extension.Result", "extension.UsageLimit", "extension.Outage", "extension.PlanUsage", "extension.RetryHintProvider"}},
	{Name: "executor.recover", Direction: HostToExtension, Lane: LaneControl, Provides: "executors", Contract: []string{"extension.Executor.Recover"}},
	{Name: "executor.resume", Direction: HostToExtension, Provides: "executors.resume", Contract: []string{"extension.ResumeExecutor.Resume"}},
	{Name: "executor.interrupt", Direction: HostToExtension, Lane: LaneControl, Provides: "executors.interrupt", Contract: []string{"extension.InterruptExecutor.Interrupt"}},
	{Name: "executor.inject", Direction: HostToExtension, Provides: "executors.inject", Contract: []string{"extension.InjectExecutor.Inject"}},
	{Name: "executor.stop", Direction: HostToExtension, Lane: LaneControl, Provides: "executors.stop", Contract: []string{"extension.StopExecutor.Stop"}},
	{Name: "executor.forget", Direction: HostToExtension, Lane: LaneControl, Provides: "executors.forget", Contract: []string{"extension.ForgetExecutor.Forget"}},
	{Name: "executor.sweep", Direction: HostToExtension, Provides: "executors.sweep", Contract: []string{"extension.StateSweeper.SweepState", "extension.StateSweepReport", "extension.StateKept"}},
	{Name: "executor.known", Direction: ExtensionToHost, Provides: "executors.sweep", Contract: []string{"extension.ExecutionKnownFunc", "extension.MaxKnownBatch"}},
	{Name: "executor.attach", Direction: HostToExtension, Provides: "executors.attach", Contract: []string{"extension.AttachExecutor.Attach"}},
	{Name: "executor.container_attach", Direction: HostToExtension, Provides: "executors.container_attach", Contract: []string{"extension.ContainerAttachExecutor.ContainerAttach", "extension.ContainerAttachRequest", "extension.ContainerAttachSpec"}},
	{Name: "executor.interactive_launch", Direction: HostToExtension, Provides: "executors.interactive_launch", Contract: []string{"extension.InteractiveLauncher.InteractiveLaunch", "extension.InteractiveLaunchRequest", "extension.InteractiveLaunchSpec"}},
	{Name: "executor.taken_in", Direction: HostToExtension, Lane: LaneControl, Provides: "executors.taken_in", Contract: []string{"extension.IntakeExecutor.TakenIn"}},
	{Name: "executor.account", Direction: HostToExtension, Provides: "executors.account", Contract: []string{"extension.AccountExecutor.Account", "extension.AccountRequest", "extension.Account", "extension.ErrNoAccount"}},
	{Name: "executor.live", Direction: HostToExtension, Provides: "executors.live", Contract: []string{"extension.LiveExecutor.Live", "extension.LiveOutput"}},
	{Name: "executor.continuity", Direction: HostToExtension, Provides: "executors.continuity", Contract: []string{"extension.ContinuityExecutor.Continuity"}},
	{Name: "executor.clear_continuity", Direction: HostToExtension, Provides: "executors.continuity", Contract: []string{"extension.ContinuityExecutor.ClearContinuity"}},
	{Name: "execution.persist_recovery", Direction: ExtensionToHost, Provides: "executors", Contract: []string{"extension.RunRequest.PersistRecovery"}},
	{Name: "execution.answered", Direction: ExtensionToHost, Provides: "executors", Contract: []string{"extension.RunRequest.Answered"}},

	// Resources: the broker an executor sees, and providers.
	{Name: "resource.acquire", Direction: ExtensionToHost, Provides: "executors.workspace", Contract: []string{"extension.ResourceBroker.Acquire"}},
	{Name: "sandbox.plan", Direction: ExtensionToHost, Provides: "executors.sandbox", Contract: []string{"extension.SandboxBroker.Plan"}},
	{Name: "sandbox.adopt", Direction: ExtensionToHost, Provides: "executors.sandbox", Contract: []string{"extension.SandboxBroker.Adopt"}},
	{Name: "sandbox.entry_plan", Direction: ExtensionToHost, Provides: "extensions.sandbox", Contract: []string{"extension.EntrySandbox"}},
	{Name: "container.launch", Direction: ExtensionToHost, Provides: "executors.container", Contract: []string{"extension.ContainerBroker.Launch"}},
	{Name: "container.adopt", Direction: ExtensionToHost, Provides: "executors.container", Contract: []string{"extension.ContainerBroker.Adopt"}},
	{Name: "container.reattach", Direction: ExtensionToHost, Provides: "executors.container", Contract: []string{"extension.ContainerBroker.Reattach"}},
	{Name: "resource.lookup", Direction: ExtensionToHost, Provides: "executors.workspace", Contract: []string{"extension.ResourceBroker.Lookup"}},
	{Name: "provider.acquire", Direction: HostToExtension, Provides: "resources", Contract: []string{"extension.ResourceProvider.Acquire", "extension.OutageError"}},
	{Name: "provider.lookup", Direction: HostToExtension, Provides: "resources", Contract: []string{"extension.ResourceProvider.Lookup"}},
	{Name: "provider.refresh", Direction: HostToExtension, Provides: "resources.refresh", Contract: []string{"extension.ResourceRefresher.Refresh", "extension.ResourceRefresh", "extension.ResourceVersion"}},
	{Name: "provider.read", Direction: HostToExtension, Provides: "resources.read", Contract: []string{"extension.ResourceReader.ReadResource", "extension.ResourceRead"}},
	{Name: "provider.make", Direction: HostToExtension, Provides: "resources.accesses", Contract: []string{"extension.InstanceProvider.MakeInstance", "extension.InstanceRequest", "extension.Instance"}},
	{Name: "provider.reach", Direction: HostToExtension, Provides: "resources.accesses", Contract: []string{"extension.InstanceProvider.ReachInstance", "extension.InstanceReach"}},
	{Name: "provider.remove", Direction: HostToExtension, Provides: "resources.accesses", Contract: []string{"extension.InstanceProvider.RemoveInstance"}},
	{Name: "provider.reconcile", Direction: HostToExtension, Provides: "resources", Contract: []string{"extension.ResourceProvider.Reconcile"}},
	{Name: "provider.owner_status", Direction: ExtensionToHost, Provides: "resources", Contract: []string{"extension.ResourceStatusFunc"}},
	{Name: "provider.step", Direction: ExtensionToHost, Provides: "resources", Contract: []string{"extension.ResourceRequest.Step"}},
	{Name: "site.run", Direction: ExtensionToHost, Provides: "resources.sites", Contract: []string{"extension.Site.Run", "extension.SiteResolver", "extension.ResourceSiteUser.UseSites"}},
	{Name: "site.store_run", Direction: ExtensionToHost, Provides: "resources.sites", Contract: []string{"extension.SiteStorer.StoreRun"}},
	{Name: "provider.sweep", Direction: HostToExtension, Provides: "resources.sweep", Contract: []string{"extension.ResourceSweeper.Sweep", "extension.ResourceSweepReport", "extension.ResourceSpare"}},
	{Name: "provider.unsaved", Direction: HostToExtension, Provides: "resources.unsaved", Contract: []string{"extension.ResourceUnsavedReporter.Unsaved", "extension.ResourceUnsaved"}},
	{Name: "sandbox_provider.plan", Direction: HostToExtension, Provides: "sandboxes", Contract: []string{"extension.SandboxProvider.Plan", "extension.SandboxPolicy", "extension.SandboxPaths"}},
	{Name: "sandbox_provider.adopt", Direction: HostToExtension, Provides: "sandboxes", Contract: []string{"extension.SandboxProvider.Adopt"}},
	{Name: "container_provider.plan", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Plan", "extension.ContainerPolicy", "extension.ContainerPlan"}},
	{Name: "container_provider.create", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Create", "extension.ContainerCreated"}},
	{Name: "container_provider.signal", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Signal", "extension.ContainerRef"}},
	{Name: "container_provider.stop", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Stop"}},
	{Name: "container_provider.inspect", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Inspect", "extension.ContainerState"}},
	{Name: "container_provider.list", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.List"}},
	{Name: "container_provider.remove", Direction: HostToExtension, Provides: "containers", Contract: []string{"extension.ContainerProvider.Remove"}},
	{Name: "container_provider.forward", Direction: HostToExtension, Provides: "containers.forward", Contract: []string{"extension.ContainerForwarder.Forward"}},
	{Name: "container_provider.place", Direction: HostToExtension, Provides: "containers.place", Contract: []string{"extension.ContainerPlacer.Place", "extension.Placement"}},
	{Name: "container_provider.deliver_forward", Direction: HostToExtension, Provides: "containers.deliver_forward", Contract: []string{"extension.ContainerForwardDeliverer.DeliverForward", "extension.ForwardMaterial"}},
	{Name: "container_provider.collect", Direction: HostToExtension, Provides: "containers.collect", Contract: []string{"extension.ContainerCollector.Collect"}},
	{Name: "container_provider.reattach", Direction: HostToExtension, Provides: "containers.reattach", Contract: []string{"extension.ContainerReattacher.Reattach", "extension.ContainerReattach", "extension.ContainerPin"}},
	{Name: "container_provider.site_run", Direction: HostToExtension, Provides: "containers.place", Contract: []string{"extension.ContainerPlacer.SiteRun", "extension.SiteCommand", "extension.SiteResult"}},
	{Name: "container_provider.store_run", Direction: HostToExtension, Provides: "containers.store", Contract: []string{"extension.ContainerStorer.StoreRun", "extension.StoreCommand", "extension.StoreResult"}},
	{Name: "tunnel.run", Direction: HostToExtension, Provides: "tunnels", Contract: []string{"extension.TunnelProvider.Run", "extension.TunnelRun", "extension.TunnelConfigSchema"}},
	{Name: "tunnel.url", Direction: ExtensionToHost, Provides: "tunnels", Contract: []string{"host:extension.TunnelProvider.Run publish"}},
	{Name: "backup_destination.write", Direction: HostToExtension, Provides: "backup_destinations", Contract: []string{"extension.BackupDestination.Put", "extension.BackupTarget", "extension.BackupFile"}},
	{Name: "backup_destination.abort", Direction: HostToExtension, Provides: "backup_destinations", Contract: []string{"host:extension.BackupDestination.Put (reader failed)"}},
	{Name: "backup_destination.list", Direction: HostToExtension, Provides: "backup_destinations", Contract: []string{"extension.BackupDestination.List"}},
	{Name: "backup_destination.files", Direction: HostToExtension, Provides: "backup_destinations", Contract: []string{"extension.BackupDestination.Files"}},
	{Name: "backup_destination.read", Direction: HostToExtension, Provides: "backup_destinations", Contract: []string{"extension.BackupDestination.Read"}},
	{Name: "backup_destination.stored", Direction: HostToExtension, Provides: "backup_destinations.prune", Contract: []string{"extension.BackupPruner.Stored", "extension.BackupStored"}},
	{Name: "backup_destination.delete", Direction: HostToExtension, Provides: "backup_destinations.prune", Contract: []string{"extension.BackupPruner.Delete"}},
	{Name: "credential.verify", Direction: HostToExtension, Provides: "verifiers", Contract: []string{"extension.CredentialVerifier.Verify", "extension.CredentialCheck", "extension.VerifiedCredential", "extension.IssuerConfigSchema"}},

	// Namespaced KV (mandatory, never negotiated) and read-only state.
	{Name: "kv.get", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Get"}},
	{Name: "kv.list", Direction: ExtensionToHost, Contract: []string{"storage.Tx.List"}},
	{Name: "kv.commit", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Put", "storage.Tx.Delete", "storage.Store.Transact", "inproc.Host.AcceptInTx", "inproc.Host.AcceptDerivedInTx", "inproc.Host.OpenedInTx"}},
	{Name: "state.work", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Work"}},
	{Name: "state.works", Direction: ExtensionToHost, Contract: []string{"storage.Tx.ListWorks", "storage.Tx.LiveWorks", "storage.Tx.QueryWorks", "storage.Tx.WorkByCorrelation"}},
	{Name: "state.executions", Direction: ExtensionToHost, Contract: []string{"storage.Tx.ListExecutions", "storage.Tx.QueryExecutions"}},
	{Name: "state.execution", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Execution"}},
	{Name: "state.event", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Event"}},
	{Name: "state.delivery", Direction: ExtensionToHost, Contract: []string{"storage.Tx.EventByDelivery"}},
	{Name: "state.events", Direction: ExtensionToHost, Contract: []string{"storage.Tx.Events", "storage.Tx.ScopeEvents", "storage.Tx.TypeEvents", "storage.Tx.CorrelationEvents", "storage.Tx.QueryEvents"}},
	{Name: "state.work_events", Direction: ExtensionToHost, Contract: []string{"storage.Tx.WorkEvents"}},
	{Name: "state.scopes", Direction: ExtensionToHost, Contract: []string{"storage.Tx.ListScopes", "storage.Tx.Scope"}},
	{Name: "state.timers", Direction: ExtensionToHost, Contract: []string{"storage.Tx.ListTimers"}},
	{Name: "state.waits", Direction: ExtensionToHost, Contract: []string{"storage.Tx.ListWaits"}},
	{Name: "state.pending", Direction: ExtensionToHost, Contract: []string{"inproc.Host.Pending", "inproc.PendingInput", "host:runtime.PendingInputsInTx"}},
	{Name: "state.retry", Direction: ExtensionToHost, Contract: []string{"inproc.Host.Retry", "inproc.RetryStatus", "host:runtime.RetryStateInTx"}},
	{Name: "state.hold", Direction: ExtensionToHost, Contract: []string{"inproc.Host.Hold", "inproc.HoldStatus", "host:runtime.HoldInTx"}},
	{Name: "state.start_delay", Direction: ExtensionToHost, Contract: []string{"inproc.Host.StartDelay", "inproc.StartDelay", "host:startDelay"}},
	{Name: "state.sequence", Direction: ExtensionToHost, Contract: []string{"storage.Tx.LatestSequence"}},

	// Timers, derived events and control, from background tasks.
	{Name: "timer.arm", Direction: ExtensionToHost, Provides: "recurrences", Contract: []string{"host:runtime.Timers.ArmRecurrence (Armer)"}},
	{Name: "timer.cancel", Direction: ExtensionToHost, Provides: "recurrences", Contract: []string{"host:runtime.Timers.Cancel (Armer)"}},
	{Name: "event.accept", Direction: ExtensionToHost, Provides: "families", Contract: []string{"host:runtime.AcceptDerivedInTx", "host:runtime.AcceptInTx", "host:runtime.Causal.Derive", "extension.Record"}},
	{Name: "work.cancel", Direction: ExtensionToHost, Provides: "work_kinds", Contract: []string{"host:runtime.Control.CancelWork"}},

	// Artifacts and secrets.
	{Name: "artifact.create", Direction: ExtensionToHost, Contract: []string{"storage.Artifacts.Create"}},
	{Name: "artifact.write", Direction: ExtensionToHost, Contract: []string{"storage.ArtifactWriter.Write (io.Writer)"}},
	{Name: "artifact.commit", Direction: ExtensionToHost, Contract: []string{"storage.ArtifactWriter.Commit"}},
	{Name: "artifact.abort", Direction: ExtensionToHost, Contract: []string{"storage.ArtifactWriter.Close (without Commit)"}},
	{Name: "artifact.read", Direction: ExtensionToHost, Contract: []string{"storage.Artifacts.Open", "extension.CallFiles"}},
	{Name: "secret.resolve", Direction: ExtensionToHost, Contract: []string{"host:connectionSecrets / host:bindingSecrets / resolver.ResolveNames"}},
	{Name: "secret.unresolved", Direction: ExtensionToHost, Contract: []string{"inproc.Host.UnresolvedBindingSecrets", "extension.UnresolvedSecret"}},
	{Name: "secret.serve", Direction: HostToExtension, Provides: "secret_schemes", Contract: []string{"extension.SecretProvider.Serve", "extension.SecretRequest", "extension.SecretRefusal"}},
	{Name: "secret.store", Direction: HostToExtension, Provides: "secret_schemes.store", Contract: []string{"extension.SecretWriter.Store", "extension.SecretWrite"}},
	{Name: "secret.delete", Direction: HostToExtension, Provides: "secret_schemes.store", Contract: []string{"extension.SecretWriter.Delete"}},
	{Name: "secret.keep", Direction: ExtensionToHost, Provides: "sign_ins", Contract: []string{"extension.KeptSecrets.KeepSecret", "extension.ErrSecretTaken"}},
	{Name: "secret.kept", Direction: ExtensionToHost, Provides: "sign_ins", Contract: []string{"extension.KeptSecrets.KeptSecret"}},
	{Name: "secret.drop", Direction: ExtensionToHost, Provides: "sign_ins", Contract: []string{"extension.KeptSecrets.DropSecret"}},
	{Name: "signin.start", Direction: HostToExtension, Provides: "sign_ins", Contract: []string{"extension.SignInProvider.SignInKinds", "extension.SignInProvider.StartSignIn", "extension.SignInKind", "extension.SignInStart", "extension.SignInPage"}},
	{Name: "signin.complete", Direction: HostToExtension, Provides: "sign_ins", Contract: []string{"extension.SignInProvider.CompleteSignIn", "extension.SignInReturn"}},
	{Name: "signin.list", Direction: HostToExtension, Provides: "sign_ins", Contract: []string{"extension.SignInProvider.SignIns", "extension.SignIn"}},
	{Name: "signin.forget", Direction: HostToExtension, Provides: "sign_ins", Contract: []string{"extension.SignInProvider.ForgetSignIn"}},

	// Background tasks, telemetry and operator surfaces.
	{Name: "task.run", Direction: HostToExtension, Provides: "tasks", Contract: []string{"host:Projector.Converge", "host:Ensure", "host:Executor.Maintain", "host:manageHooks", "host:hostWatch", "host:publishJobRuns"}},
	{Name: "task.wake", Direction: ExtensionToHost, Provides: "tasks", Contract: []string{"inproc.Host.WakeTask"}},
	{Name: "telemetry.export", Direction: HostToExtension, Provides: "exporters", Contract: []string{"observability.Exporter.Export"}},
	{Name: "telemetry.metrics", Direction: HostToExtension, Permission: PermissionTelemetryMetrics, Contract: []string{"observability.MetricExporter.ExportMetrics"}},
	{Name: "telemetry.traces", Direction: HostToExtension, Permission: PermissionTelemetryTraces, Contract: []string{"observability.SpanExporter.ExportSpans"}},
	{Name: "telemetry.sink", Direction: HostToExtension, Permission: PermissionTelemetrySink, Contract: []string{"inproc.Sink.Capture"}},
	{Name: "telemetry.capture", Direction: ExtensionToHost, Permission: PermissionTelemetryCapture, Contract: []string{"inproc.Host.Capture"}},
	{Name: "action.list", Direction: ExtensionToHost, Permission: PermissionActionSubmit, Contract: []string{"inproc.Host.Actions", "extension.ActionOffer"}},
	{Name: "request.list", Direction: ExtensionToHost, Permission: PermissionActionSubmit, Contract: []string{"inproc.Host.Requests", "extension.RequestOffer"}},
	{Name: "action.submit", Direction: ExtensionToHost, Permission: PermissionActionSubmit, Contract: []string{"inproc.Host.Act", "extension.ActRequest", "extension.ActResult"}},
	{Name: "probe.serve", Direction: HostToExtension, Provides: "probes", Contract: []string{"extension.SetupProbes.SetupProbes"}},
	{Name: "probe.list", Direction: ExtensionToHost, Permission: PermissionProbes, Contract: []string{"inproc.Host.Probes", "extension.SetupProbe.Name", "extension.SetupProbe.Summary", "extension.SetupProbe.Args"}},
	{Name: "probe.run", Direction: ExtensionToHost, Permission: PermissionProbes, Contract: []string{"extension.SetupProbe.Run", "extension.ProbeResult"}},
	{Name: "config.base", Direction: ExtensionToHost, Permission: PermissionConfigRead, Contract: []string{"inproc.Host.Config", "inproc.ConfigHost.Base", "inproc.ConfigBase"}},
	{Name: "config.edit", Direction: ExtensionToHost, Permission: PermissionConfigRead, Contract: []string{"inproc.ConfigHost.Edit", "inproc.ConfigEdited"}},
	{Name: "config.validate", Direction: ExtensionToHost, Permission: PermissionConfigRead, Contract: []string{"inproc.ConfigHost.Validate", "inproc.ConfigDiagnostic"}},
	{Name: "config.candidate", Direction: HostToExtension, Provides: "config_candidate", Permission: PermissionConfigRead, Contract: []string{"extension.ConfigCandidate.ConfigCandidate", "extension.Candidate", "extension.CandidateChange", "extension.CandidateEdit"}},
	{Name: "config.trace", Direction: ExtensionToHost, Permission: PermissionConfigRead, Contract: []string{"inproc.ConfigHost.Trace", "inproc.CandidateTrace"}},
	{Name: "check.run", Direction: HostToExtension, Provides: "checks", Contract: []string{"host:runtime.Check (Checks, DeepChecks)"}},
	{Name: "run.environment", Direction: HostToExtension, Provides: "run_environment", Contract: []string{"extension.RunEnvironment.RunEnvironment", "extension.RunLayerProvider.RunLayer", "extension.RunEnvironmentRequest", "extension.RunLayer", "extension.ExecutionContext.Env"}},
	{Name: "work.annotate", Direction: HostToExtension, Provides: "annotate", Contract: []string{"host:management Annotate"}},
	{Name: "work.actions", Direction: HostToExtension, Provides: "actions", Contract: []string{"extension.ActionProvider.Actions", "extension.ActionTarget", "extension.Action"}},
	{Name: "work.requests", Direction: HostToExtension, Provides: "actions", Contract: []string{"extension.RequestProvider.Requests", "extension.Request"}},
	{Name: "work.act", Direction: HostToExtension, Provides: "actions", Contract: []string{"extension.ActionProvider.Invoke", "extension.ActionCall", "extension.Caller", "extension.ActionPlan", "extension.OperationError"}},
	{Name: "view.render", Direction: HostToExtension, Provides: "panels", Contract: []string{"extension.PanelProvider.Panels", "extension.Panel", "extension.PanelSection"}},

	// Setup runs at CLI time with host prompts and the secret store.
	{Name: "setup.run", Direction: HostToExtension, Provides: "setup", Contract: []string{"extension.Setup.Setup", "extension.Setup.SetupInfo", "extension.SetupResult", "extension.SetupHost.Config", "extension.SetupHost.Cwd", "extension.SetupHost.StateDir", "extension.SetupHost.DryRun"}},
	{Name: "setup.print", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.Printf"}},
	{Name: "setup.prompt", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.Prompt"}},
	{Name: "setup.choose", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.Choose"}},
	{Name: "setup.open_url", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.OpenURL"}},
	{Name: "setup.store_secret", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.StoreSecret"}},
	{Name: "setup.look_path", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.LookPath"}},
	{Name: "setup.run_command", Direction: ExtensionToHost, Provides: "setup", Contract: []string{"extension.SetupHost.Run"}},
}

// Lookup returns the catalogue entry for name.
func Lookup(name string) (Method, bool) {
	for _, m := range Methods {
		if m.Name == name {
			return m, true
		}
	}
	return Method{}, false
}
