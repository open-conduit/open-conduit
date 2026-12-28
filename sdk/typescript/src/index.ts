// @open-conduit/sdk: build an Open Conduit extension in TypeScript.
//
//   import { extension, t, OperationError } from "@open-conduit/sdk";
//
//   const ext = extension("weather", { version: "0.1.0" })
//     .operation("weather.forecast", {
//       input: t.object({ city: t.string({ description: "The city, by name." }) }),
//       guidance: "Call `weather.forecast` before planning anything outdoors.",
//       handler: async ({ city }) => ({ city, summary: "sunny" }),
//     });
//   await ext.main();
//
// The guide is site/src/content/docs/architecture/extension-packaging.md.

export {
  extension,
  Extension,
  Server,
  ProtocolVersions,
  ContainerLabel,
} from "./extension.ts";
export type {
  CallContext,
  CheckContext,
  CheckFn,
  CommitOut,
  ContainerConfig,
  ContainerContext,
  ContainerPlanRequest,
  ContainerReattach,
  ForwardMaterial,
  ContainerSpec,
  ContainerStatus,
  Context,
  EmitOut,
  EmitSpec,
  EntryOf,
  EntryTypeSpec,
  IngressTypeSpec,
  ChoicesFn,
  MigrateFn,
  OperationSpec,
  Options,
  PushDelivery,
  RouteCall,
  RouteSpec,
  SampleCall,
  CredentialCheck,
  SecretDeleteRequest,
  SecretRequest,
  SecretSchemeSpec,
  SecretWrite,
  SiteOutcome,
  SiteRun,
  StoreOutcome,
  StoreRun,
  SourceAddress,
  SourceSpec,
  TaskFn,
  VerifiedCredential,
  VerifierSpec,
  WaitAnswer,
  WaitOut,
  WaitSpec,
  WebhookContext,
  WebhookRequest,
  WebhookResponse,
  WorkKindSpec,
} from "./extension.ts";
export {
  LocalOperator,
  PanelLimits,
  RequestState,
  Tone,
  panelProblem,
} from "./actions.ts";
export type {
  ActionCall,
  ActionCaller,
  ActionPlan,
  ActionsSpec,
  AnnotateFn,
  PageSpec,
  Panel,
  PanelMessage,
  PanelSection,
  RequestInfo,
} from "./actions.ts";
export { ProbeFailure } from "./probe.ts";
export type { SignInPage, SignInRequest, SignInSpec } from "./signin.ts";
export type { SignIn } from "./wire.ts";
export type {
  ProbeArgSpec,
  ProbeConnection,
  ProbeContext,
  ProbeFailureCode,
  ProbeSecrets,
  ProbeOutput,
  ProbeSpec,
} from "./probe.ts";
export { ResourceMode, ResourceSetupError } from "./resources.ts";
export type {
  InstanceMade,
  InstanceReach,
  InstanceRequest,
  LeaseAttention,
  ResourceInstances,
  ResourceLossReport,
  ResourceUnsettledReport,
  ReconcileReport,
  ResourceAcquisition,
  ResourceContext,
  ResourceModeName,
  ResourceOut,
  ResourceOwnerStatus,
  ResourceProviderSpec,
  ResourceRefresh,
  ResourceStatusFn,
  Site,
  SiteCommandInput,
  SiteRunResult,
  SiteStore,
} from "./resources.ts";
export { SandboxSignals } from "./sandbox.ts";
export type {
  SandboxAdoptRequest,
  SandboxContext,
  SandboxPlanOut,
  SandboxPlanRequest,
  SandboxProviderSpec,
} from "./sandbox.ts";
export { TunnelConfigError, checkPublicURL } from "./tunnel.ts";
export { ChangeState, SetupNoInput, SetupUsageError } from "./setup.ts";
export type {
  Candidate,
  CandidateChange,
  CandidateEdit,
  ConfigCandidateFn,
  GroupedChange,
  SetupHost,
  SetupResult,
  SetupSpec,
} from "./setup.ts";
export type {
  DependencyFilterFn,
  GateCall,
  GateWait,
  OperationGateFn,
  RecurrenceCall,
  RecurrenceFn,
  RecurrenceNext,
  DescribeFn,
  Description,
  RenderFn,
  ResolvedTarget,
  SegmentEndFn,
  StartCall,
  StartGateFn,
  TargetFn,
  ErasedWork,
  WorkErasedFn,
} from "./hooks.ts";
export {
  MaxRunFileBytes,
  MaxRunFiles,
  appliedEnv,
  checkRunFiles,
} from "./telemetry.ts";
export type {
  ExporterSpec,
  MetricsFn,
  RunEnvironmentFn,
  RunEnvironmentRequest,
  RunLayer,
  SinkFn,
  TracesFn,
} from "./telemetry.ts";
export type {
  PublishFn,
  TunnelProviderSpec,
  TunnelRunRequest,
} from "./tunnel.ts";
export {
  BackupManifest,
  validBackupBundle,
  validBackupPath,
} from "./backup.ts";
export type {
  BackupChunk,
  BackupDestinationSpec,
  BackupFile,
  BackupTarget,
} from "./backup.ts";
export {
  ArtifactCode,
  ArtifactError,
  ArtifactStoreChunk,
  ArtifactStoreVersion,
  serveArtifactProvider,
  serveArtifactStore,
} from "./artifactstore.ts";
export type {
  ArtifactBackend,
  ArtifactProvider,
  StoredArtifactRef,
  ArtifactStore,
  ArtifactWriter,
  Ownership,
  StoredArtifact,
} from "./artifactstore.ts";
export {
  MaxKnownBatch,
  fromWireResult,
  invalidResult,
  wireResult,
} from "./executor.ts";
export type {
  Account,
  AccountRequest,
  AcquiredResource,
  AttemptRequest,
  ContainerAttachRequest,
  ContainerAttachSpec,
  ContainerBroker,
  ContainerExitStatus,
  ExecutorCapabilities,
  ExecutorContext,
  ExecutorResult,
  ExecutorSpec,
  InteractiveLaunchRequest,
  InteractiveLaunchSpec,
  KnownFn,
  LaunchPlan,
  LiveOut,
  OutcomeKind,
  PlanReading,
  PlanReadingWindow,
  ResourceBroker,
  ResourceRequest,
  RunHandle,
  SandboxBroker,
  SweepReport,
  ToolbeltTransport,
  UsageRecord,
} from "./executor.ts";
export { Toolbelt, ToolbeltError, TurnEnded, toolbelt } from "./toolbelt.ts";
export type {
  CallOptions,
  ToolResult,
  ToolWait,
  ToolbeltOptions,
  TurnEnd,
} from "./toolbelt.ts";
export { Host, MaxWorksPage, text } from "./host.ts";
export type {
  Accept,
  Batch,
  Commit,
  Caller,
  DeliveryInput,
  Entry,
  EventsQuery,
  Put,
  Value,
  WorksQuery,
} from "./host.ts";
export { t, check, diagnose, matches, isRecord } from "./schema.ts";
export type { Infer, Type } from "./schema.ts";
export {
  Code,
  OperationError,
  ProtocolError,
  NoCapacityError,
  OutageError,
  ConfigError,
  CredentialRefusal,
  SecretRefusal,
  SecretUnowned,
  validSecretCode,
  pointer,
  CancelledError,
  TransportError,
  isProtocolCode,
} from "./errors.ts";
export type { ConfigDiagnostic, NoCapacityOptions } from "./errors.ts";
export {
  dialForward,
  forwardAddress,
  forwardClientOptions,
  ForwardPortFile,
  ForwardHostFile,
  forwardFiles,
  ForwardCAFile,
  ForwardCertFile,
  ForwardServerName,
} from "./forward.ts";
export {
  Conn,
  MaxMessageBytes,
  MaxChunkBytes,
  MaxInflight,
  MaxControlInflight,
  laneOf,
} from "./jsonrpc.ts";
export * from "./wire.ts";
