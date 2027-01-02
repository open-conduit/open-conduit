package protocol_test

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/observability"
	"github.com/open-conduit/open-conduit/protocol"
)

// The TypeScript SDK's wire messages (sdk/typescript/src/wire.ts) are
// schemas written by hand. Each names the Go type it encodes, and every
// field must be one of that type's JSON fields, so renaming or removing a
// Go field fails here rather than in a TypeScript extension at run time. A
// field the TypeScript side requires must not be omitempty in Go, since Go
// may leave it out; and in a message the SDK decodes, a Go slice, map or
// pointer that isn't omitempty must be nullable, since Go sends nil as null.
var typescriptWire = map[string]any{
	"Payload":                               protocol.Payload{},
	"Key":                                   protocol.Key{},
	"Event":                                 protocol.Event{},
	"AcceptedEvent":                         protocol.AcceptedEvent{},
	"Erasure":                               protocol.Erasure{},
	"DisplayLink":                           protocol.DisplayLink{},
	"Display":                               protocol.Display{},
	"Work":                                  protocol.Work{},
	"PendingInput":                          protocol.PendingInput{},
	"RetryStatus":                           protocol.RetryStatus{},
	"LeaseRef":                              protocol.LeaseRef{},
	"Authority":                             protocol.Authority{},
	"HostInfo":                              protocol.HostInfo{},
	"InitializeParams":                      protocol.InitializeParams{},
	"InitializeResult":                      protocol.InitializeResult{},
	"ConnectionEntry":                       protocol.ConnectionEntry{},
	"ConfigEntry":                           protocol.ConfigEntry{},
	"ScopeConnections":                      protocol.ScopeConnections{},
	"BindingResource":                       protocol.BindingResource{},
	"AccessDecl":                            protocol.AccessDecl{},
	"KVState":                               protocol.KVState{},
	"ConfigureParams":                       protocol.ConfigureParams{},
	"ConfigureResult":                       protocol.ConfigureResult{},
	"ValidateParams":                        protocol.ValidateParams{},
	"OperationParams":                       protocol.OperationParams{},
	"OperationResult":                       protocol.OperationResult{},
	"TaskRunParams":                         protocol.TaskRunParams{},
	"TaskRunResult":                         protocol.TaskRunResult{},
	"TaskWake":                              protocol.TaskWake{},
	"CheckRunParams":                        protocol.CheckRunParams{},
	"CheckRunResult":                        protocol.CheckRunResult{},
	"KVGetParams":                           protocol.KVGetParams{},
	"KVEntry":                               protocol.KVEntry{},
	"KVGetResult":                           protocol.KVGetResult{},
	"KVListParams":                          protocol.KVListParams{},
	"KVListResult":                          protocol.KVListResult{},
	"KVCheck":                               protocol.KVCheck{},
	"KVPut":                                 protocol.KVPut{},
	"KVDelete":                              protocol.KVDelete{},
	"KVCommitParams":                        protocol.KVCommitParams{},
	"Opened":                                protocol.Opened{},
	"ItemNews":                              protocol.ItemNews{},
	"StateParams":                           protocol.StateParams{},
	"WorkCursor":                            protocol.WorkCursor{},
	"EventsPage":                            protocol.EventsPage{},
	"WorksPage":                             protocol.WorksPage{},
	"EventAcceptParams":                     protocol.EventAcceptParams{},
	"EventAcceptResult":                     protocol.EventAcceptResult{},
	"SecretResolveParams":                   protocol.SecretResolveParams{},
	"SecretResolveResult":                   protocol.SecretResolveResult{},
	"SecretUnresolvedParams":                protocol.SecretUnresolvedParams{},
	"SecretKeepParams":                      protocol.SecretKeepParams{},
	"SecretKeptParams":                      protocol.SecretKeptParams{},
	"SecretKeptResult":                      protocol.SecretKeptResult{},
	"SignInDecl":                            protocol.SignInDecl{},
	"SignInStartParams":                     protocol.SignInStartParams{},
	"SignInStartResult":                     protocol.SignInStartResult{},
	"SignInCompleteParams":                  protocol.SignInCompleteParams{},
	"SignIn":                                protocol.SignIn{},
	"SignInListResult":                      protocol.SignInListResult{},
	"SignInForgetParams":                    protocol.SignInForgetParams{},
	"UnresolvedSecret":                      protocol.UnresolvedSecret{},
	"SecretUnresolvedResult":                protocol.SecretUnresolvedResult{},
	"ResourceOwner":                         protocol.ResourceOwner{},
	"SandboxNeeds":                          protocol.SandboxNeeds{},
	"SandboxLaunch":                         protocol.SandboxLaunch{},
	"SandboxPaths":                          protocol.SandboxPaths{},
	"ContainerRef":                          protocol.ContainerRef{},
	"ContainerState":                        protocol.ContainerState{},
	"ContainerPlan":                         protocol.ContainerPlan{},
	"ContainerSize":                         protocol.ContainerSize{},
	"ContainerCreated":                      protocol.ContainerCreated{},
	"ContainerPin":                          protocol.ContainerPin{},
	"ContainerProviderPlanParams":           protocol.ContainerProviderPlanParams{},
	"ContainerProviderCreateParams":         protocol.ContainerProviderCreateParams{},
	"ContainerProviderRefParams":            protocol.ContainerProviderRefParams{},
	"ContainerProviderListParams":           protocol.ContainerProviderListParams{},
	"ContainerList":                         protocol.ContainerList{},
	"ContainerProviderForwardParams":        protocol.ContainerProviderForwardParams{},
	"ForwardMaterial":                       protocol.ForwardMaterial{},
	"ContainerProviderDeliverForwardParams": protocol.ContainerProviderDeliverForwardParams{},
	"ContainerForward":                      protocol.ContainerForward{},
	"ContainerProviderPlaceParams":          protocol.ContainerProviderPlaceParams{},
	"Placement":                             protocol.Placement{},
	"SiteCommand":                           protocol.SiteCommand{},
	"SiteResult":                            protocol.SiteResult{},
	"ContainerProviderSiteRunParams":        protocol.ContainerProviderSiteRunParams{},
	"StoreCommand":                          protocol.StoreCommand{},
	"StoreResult":                           protocol.StoreResult{},
	"ContainerProviderStoreRunParams":       protocol.ContainerProviderStoreRunParams{},
	"ContainerProviderReattachParams":       protocol.ContainerProviderReattachParams{},
	"ContainerUse":                          protocol.ContainerUse{},
	"ContainerDecl":                         protocol.ContainerDecl{},
	"ContainerCase":                         protocol.ContainerCase{},
	"BackupTargetParams":                    protocol.BackupTargetParams{},
	"BackupWriteParams":                     protocol.BackupWriteParams{},
	"BackupAbortParams":                     protocol.BackupAbortParams{},
	"BackupListParams":                      protocol.BackupListParams{},
	"BackupListResult":                      protocol.BackupListResult{},
	"BackupFilesParams":                     protocol.BackupFilesParams{},
	"BackupFileEntry":                       protocol.BackupFileEntry{},
	"BackupFilesResult":                     protocol.BackupFilesResult{},
	"BackupStoredParams":                    protocol.BackupStoredParams{},
	"BackupStoredEntry":                     protocol.BackupStoredEntry{},
	"BackupStoredResult":                    protocol.BackupStoredResult{},
	"BackupDeleteParams":                    protocol.BackupDeleteParams{},
	"BackupReadParams":                      protocol.BackupReadParams{},
	"BackupReadResult":                      protocol.BackupReadResult{},
	"BackupDestinationDecl":                 protocol.BackupDestinationDecl{},
	"CredentialVerifyParams":                protocol.CredentialVerifyParams{},
	"CredentialVerifyResult":                protocol.CredentialVerifyResult{},
	"SecretServeParams":                     protocol.SecretServeParams{},
	"SecretServeResult":                     protocol.SecretServeResult{},
	"SecretStoreParams":                     protocol.SecretStoreParams{},
	"SecretStoreResult":                     protocol.SecretStoreResult{},
	"SecretDeleteParams":                    protocol.SecretDeleteParams{},
	"SecretDeleteResult":                    protocol.SecretDeleteResult{},
	"ArtifactCreateParams":                  protocol.ArtifactCreateParams{},
	"ArtifactCreateResult":                  protocol.ArtifactCreateResult{},
	"ArtifactWriteParams":                   protocol.ArtifactWriteParams{},
	"ArtifactTarget":                        protocol.ArtifactTarget{},
	"ArtifactReadParams":                    protocol.ArtifactReadParams{},
	"ArtifactReadResult":                    protocol.ArtifactReadResult{},
	"ToolbeltFile":                          extension.File{},
	"ArtifactRef":                           protocol.ArtifactRef{},
	"Source":                                protocol.Source{},
	"Delivery":                              protocol.Delivery{},
	"EventFamily":                           protocol.EventFamily{},
	"Observation":                           protocol.Observation{},
	"PushResult":                            protocol.PushResult{},
	"Scan":                                  protocol.Scan{},
	"Snapshot":                              protocol.Snapshot{},
	"UnreadItem":                            protocol.UnreadItem{},
	"SourceDecl":                            protocol.SourceDecl{},
	"IngressPushParams":                     protocol.IngressPushParams{},
	"IngressReconcileParams":                protocol.IngressReconcileParams{},
	"IngressDeliverParams":                  protocol.IngressDeliverParams{},
	"IngressDeliverResult":                  protocol.IngressDeliverResult{},
	"WebhookHandleParams":                   protocol.WebhookHandleParams{},
	"WebhookHandleResult":                   protocol.WebhookHandleResult{},
	"AddressSender":                         protocol.AddressSender{},
	"DeliveryAddress":                       protocol.DeliveryAddress{},
	"AddressListResult":                     protocol.AddressListResult{},
	"AddressRevealParams":                   protocol.AddressRevealParams{},
	"AddressRevealResult":                   protocol.AddressRevealResult{},
	"ChoiceListParams":                      protocol.ChoiceListParams{},
	"Choice":                                protocol.Choice{},
	"ChoiceListResult":                      protocol.ChoiceListResult{},
	"Route":                                 protocol.Route{},
	"Scope":                                 protocol.Scope{},
	"RouteInput":                            protocol.RouteInput{},
	"RouteDecision":                         protocol.RouteDecision{},
	"RouteSample":                           protocol.RouteSample{},
	"RouteMatchParams":                      protocol.RouteMatchParams{},
	"RouteSamplesParams":                    protocol.RouteSamplesParams{},
	"RouteSamplesResult":                    protocol.RouteSamplesResult{},
	"WorkKindTriggerParams":                 protocol.WorkKindTriggerParams{},
	"WorkKindTriggerResult":                 protocol.WorkKindTriggerResult{},
	"WaitRequest":                           protocol.WaitRequest{},
	"Dependency":                            protocol.Dependency{},
	"WaitPlan":                              protocol.WaitPlan{},
	"EmitPlan":                              protocol.EmitPlan{},
	"Emitted":                               protocol.Emitted{},
	"EmitRecord":                            protocol.Record{},
	"EmitCommit":                            protocol.EmitCommit{},
	"EmitCommitParams":                      protocol.EmitCommitParams{},
	"SchemaDecl":                            protocol.SchemaDecl{},
	"RouteDecl":                             protocol.RouteDecl{},
	"WorkKindDecl":                          protocol.WorkKindDecl{},
	"Family":                                protocol.Family{},
	"ExtensionDecl":                         protocol.ExtensionDecl{},
	"OperationDecl":                         protocol.OperationDecl{},
	"ToolsetDecl":                           protocol.ToolsetDecl{},
	"ToolsetOperation":                      extension.ToolsetOperation{},
	"TaskDecl":                              protocol.TaskDecl{},
	"CheckDecl":                             protocol.CheckDecl{},
	"FieldDecl":                             protocol.FieldDecl{},
	"VerifierDecl":                          protocol.VerifierDecl{},
	"SecretSchemeDecl":                      protocol.SecretSchemeDecl{},
	"Provides":                              protocol.Provides{},
	"Manifest":                              protocol.Manifest{},
	"VerifierCase":                          protocol.VerifierCase{},
	"CertificationFile":                     protocol.CertificationFile{},
	"Fixture":                               protocol.Fixture{},
	"OperationCase":                         protocol.OperationCase{},
	"Lease":                                 protocol.Lease{},
	"Outcome":                               protocol.Outcome{},
	"Execution":                             protocol.Execution{},
	"ExecutionContext":                      protocol.ExecutionContext{},
	"RunRequest":                            protocol.RunRequest{},
	"ExecutorRunParams":                     protocol.ExecutorRunParams{},
	"ExecutorRunResult":                     protocol.ExecutorRunResult{},
	"ExecutorWaitParams":                    protocol.ExecutorWaitParams{},
	"ExecutorTargetParams":                  protocol.ExecutorTargetParams{},
	"PersistRecoveryParams":                 protocol.PersistRecoveryParams{},
	"ExecutionAnsweredParams":               protocol.ExecutionAnsweredParams{},
	"Usage":                                 protocol.Usage{},
	"WorkspaceRecord":                       protocol.WorkspaceRecord{},
	"Result":                                protocol.Result{},
	"ExecutorSweepParams":                   protocol.ExecutorSweepParams{},
	"ExecutorKnownParams":                   protocol.ExecutorKnownParams{},
	"ExecutorKnown":                         protocol.ExecutorKnown{},
	"StateKept":                             protocol.StateKept{},
	"StateSweepReport":                      protocol.StateSweepReport{},
	"LiveOutput":                            protocol.LiveOutput{},
	"TakenInResult":                         protocol.TakenInResult{},
	"ExecutorAccountParams":                 protocol.ExecutorAccountParams{},
	"AccountResult":                         protocol.AccountResult{},
	"UsageLimit":                            protocol.UsageLimit{},
	"Outage":                                protocol.Outage{},
	"PlanUsage":                             protocol.PlanUsage{},
	"PlanWindow":                            protocol.PlanWindow{},
	"HoldStatus":                            protocol.HoldStatus{},
	"StartDelay":                            protocol.StartDelay{},
	"LiveResult":                            protocol.LiveResult{},
	"AttachSpec":                            protocol.AttachSpec{},
	"Resource":                              protocol.Resource{},
	"ResourceAcquireParams":                 protocol.ResourceAcquireParams{},
	"ResourceLookupParams":                  protocol.ResourceLookupParams{},
	"ResourceResult":                        protocol.ResourceResult{},
	"Capabilities":                          protocol.Capabilities{},
	"Controls":                              protocol.Controls{},
	"ExecutorDecl":                          protocol.ExecutorDecl{},
	"ExecutorCase":                          protocol.ExecutorCase{},
	"InjectCase":                            protocol.InjectCase{},
	"ActionTarget":                          protocol.ActionTarget{},
	"Caller":                                protocol.Caller{},
	"WorkActionsParams":                     protocol.WorkActionsParams{},
	"Action":                                protocol.Action{},
	"WorkActionsResult":                     protocol.WorkActionsResult{},
	"WorkActParams":                         protocol.WorkActParams{},
	"WorkActResult":                         protocol.WorkActResult{},
	"WorkRequestsParams":                    protocol.WorkRequestsParams{},
	"WordingField":                          protocol.WordingField{},
	"ChoiceWording":                         protocol.ChoiceWording{},
	"Wording":                               protocol.Wording{},
	"Request":                               protocol.Request{},
	"WorkRequestsResult":                    protocol.WorkRequestsResult{},
	"ViewRenderParams":                      protocol.ViewRenderParams{},
	"PanelField":                            protocol.PanelField{},
	"PanelTable":                            protocol.PanelTable{},
	"PanelMessage":                          protocol.PanelMessage{},
	"PanelLink":                             protocol.PanelLink{},
	"PanelSection":                          protocol.PanelSection{},
	"Panel":                                 protocol.Panel{},
	"ViewRenderResult":                      protocol.ViewRenderResult{},
	"WorkAnnotateParams":                    protocol.WorkAnnotateParams{},
	"Annotation":                            protocol.Annotation{},
	"WorkAnnotateResult":                    protocol.WorkAnnotateResult{},
	"ProbeArg":                              protocol.ProbeArg{},
	"ProbeInfo":                             protocol.ProbeInfo{},
	"ProbeRunParams":                        protocol.ProbeRunParams{},
	"ProbeRunResult":                        protocol.ProbeRunResult{},
	"PageDecl":                              protocol.PageDecl{},
	"AcquireSite":                           protocol.AcquireSite{},
	"ProviderAcquireParams":                 protocol.ProviderAcquireParams{},
	"ProviderLookupParams":                  protocol.ProviderLookupParams{},
	"ProviderStepParams":                    protocol.ProviderStepParams{},
	"ProviderRefreshParams":                 protocol.ProviderRefreshParams{},
	"ProviderReadParams":                    protocol.ProviderReadParams{},
	"ProviderReadResult":                    protocol.ProviderReadResult{},
	"ProviderInstanceParams":                protocol.ProviderInstanceParams{},
	"ProviderMakeResult":                    protocol.ProviderMakeResult{},
	"ProviderReachResult":                   protocol.ProviderReachResult{},
	"ResourceAccess":                        extension.ResourceAccess{},
	"ResourceGrant":                         extension.ResourceGrant{},
	"ResourceVersion":                       protocol.ResourceVersion{},
	"SiteRunParams":                         protocol.SiteRunParams{},
	"SiteStoreRunParams":                    protocol.SiteStoreRunParams{},
	"OwnerStatusParams":                     protocol.OwnerStatusParams{},
	"OwnerStatus":                           protocol.OwnerStatus{},
	"ProviderReconcileParams":               protocol.ProviderReconcileParams{},
	"ResourceLeaseReport":                   protocol.ResourceLeaseReport{},
	"ResourceLoss":                          protocol.ResourceLoss{},
	"ResourceUnsettled":                     protocol.ResourceUnsettled{},
	"ResourceReport":                        protocol.ResourceReport{},
	"ResourceSpare":                         protocol.ResourceSpare{},
	"ResourceSweepReport":                   protocol.ResourceSweepReport{},
	"ResourceUnsaved":                       protocol.ResourceUnsaved{},
	"ProviderUnsavedParams":                 protocol.ProviderUnsavedParams{},
	"ProviderUnsavedResult":                 protocol.ProviderUnsavedResult{},
	"SandboxPlan":                           protocol.SandboxPlan{},
	"HeldPath":                              protocol.HeldPath{},
	"SandboxProviderPlanParams":             protocol.SandboxProviderPlanParams{},
	"SandboxProviderAdoptParams":            protocol.SandboxProviderAdoptParams{},
	"TunnelRunParams":                       protocol.TunnelRunParams{},
	"TunnelURLParams":                       protocol.TunnelURLParams{},
	"ValidateResult":                        protocol.ValidateResult{},
	"VersionProbe":                          protocol.Probe{},
	"LaunchParams":                          protocol.LaunchParams{},
	"SandboxAdoptParams":                    protocol.SandboxAdoptParams{},
	"ContainerAdoptParams":                  protocol.ContainerAdoptParams{},
	"ContainerReattachParams":               protocol.ContainerReattachParams{},
	"ContainerExit":                         protocol.ContainerExit{},
	"ContainerAttachParams":                 protocol.ContainerAttachParams{},
	"ContainerAttachSpec":                   protocol.ContainerAttachSpec{},
	"InteractiveLaunchParams":               protocol.InteractiveLaunchParams{},
	"InteractiveLaunchSpec":                 protocol.InteractiveLaunchSpec{},
	"SettingDecl":                           protocol.SettingDecl{},
	"ResourceDecl":                          protocol.ResourceDecl{},
	"SandboxDecl":                           protocol.SandboxDecl{},
	"TunnelDecl":                            protocol.TunnelDecl{},
	"ResourceCase":                          protocol.ResourceCase{},
	"SandboxCase":                           protocol.SandboxCase{},
	"TunnelCase":                            protocol.TunnelCase{},
	"Correlation":                           protocol.Correlation{},
	"TelemetryRecord":                       protocol.TelemetryRecord{},
	"TelemetryExportParams":                 protocol.TelemetryExportParams{},
	"MetricPoint":                           observability.MetricPoint{},
	"Metric":                                observability.Metric{},
	"TelemetryMetricsParams":                protocol.TelemetryMetricsParams{},
	"AttributeValue":                        observability.AttributeValue{},
	"SpanLink":                              observability.SpanLink{},
	"Span":                                  observability.Span{},
	"TelemetryTracesParams":                 protocol.TelemetryTracesParams{},
	"TelemetryEvent":                        protocol.TelemetryEvent{},
	"RunEnvironmentParams":                  protocol.RunEnvironmentParams{},
	"RunEnvironmentResult":                  protocol.RunEnvironmentResult{},
	"ConfigBaseResult":                      protocol.ConfigBaseResult{},
	"ConfigEditParams":                      protocol.ConfigEditParams{},
	"ConfigEditResult":                      protocol.ConfigEditResult{},
	"ConfigHandleParams":                    protocol.ConfigHandleParams{},
	"ConfigDiagnostic":                      protocol.ConfigDiagnostic{},
	"ConfigValidateResult":                  protocol.ConfigValidateResult{},
	"ConfigTraceParams":                     protocol.ConfigTraceParams{},
	"ConfigTraceSample":                     protocol.ConfigTraceSample{},
	"ConfigTraceResult":                     protocol.ConfigTraceResult{},
	"ConfigCandidateParams":                 protocol.ConfigCandidateParams{},
	"CandidateChange":                       protocol.CandidateChange{},
	"CandidateEdit":                         protocol.CandidateEdit{},
	"ConfigCandidateResult":                 protocol.ConfigCandidateResult{},
	"SetupRunParams":                        protocol.SetupRunParams{},
	"SetupRunResult":                        protocol.SetupRunResult{},
	"SetupPrintParams":                      protocol.SetupPrintParams{},
	"SetupPromptParams":                     protocol.SetupPromptParams{},
	"SetupAnswer":                           protocol.SetupAnswer{},
	"SetupChooseParams":                     protocol.SetupChooseParams{},
	"SetupURLParams":                        protocol.SetupURLParams{},
	"SetupSecretParams":                     protocol.SetupSecretParams{},
	"SetupLookPathParams":                   protocol.SetupLookPathParams{},
	"SetupCommandParams":                    protocol.SetupCommandParams{},
	"SetupDecl":                             protocol.SetupDecl{},
	"SetupFlag":                             protocol.SetupFlag{},
	"Timer":                                 protocol.Timer{},
	"RecurrenceNextParams":                  protocol.RecurrenceNextParams{},
	"RecurrenceNextResult":                  protocol.RecurrenceNextResult{},
	"DependencyFilterParams":                protocol.DependencyFilterParams{},
	"DependencyFilterResult":                protocol.DependencyFilterResult{},
	"OperationGateParams":                   protocol.OperationGateParams{},
	"OperationGateResult":                   protocol.OperationGateResult{},
	"WorkAdmitParams":                       protocol.WorkAdmitParams{},
	"StartHold":                             protocol.StartHold{},
	"WorkAdmitResult":                       protocol.WorkAdmitResult{},
	"WorkSettleHoldParams":                  protocol.WorkSettleHoldParams{},
	"WorkSettleHoldResult":                  protocol.WorkSettleHoldResult{},
	"TargetResolveParams":                   protocol.TargetResolveParams{},
	"TargetResolveResult":                   protocol.TargetResolveResult{},
	"SegmentEndedParams":                    protocol.SegmentEndedParams{},
	"WorkErasedParams":                      protocol.WorkErasedParams{},
	"WorkErasedResult":                      protocol.WorkErasedResult{},
	"EventDescribeParams":                   protocol.EventDescribeParams{},
	"EventDescribeResult":                   protocol.EventDescribeResult{},
	"EventDescription":                      protocol.EventDescription{},
	"EventRenderParams":                     protocol.EventRenderParams{},
	"EventRenderResult":                     protocol.EventRenderResult{},
	"EventRenderOwnedParams":                protocol.EventRenderOwnedParams{},
	"ScopeAuthorizeParams":                  protocol.ScopeAuthorizeParams{},
	"ScopeAuthorizeResult":                  protocol.ScopeAuthorizeResult{},
	"TimerArmParams":                        protocol.TimerArmParams{},
	"TimerCancelParams":                     protocol.TimerCancelParams{},
	"WorkCancelParams":                      protocol.WorkCancelParams{},
	"WorkCancelResult":                      protocol.WorkCancelResult{},
	"ActionSubmitParams":                    protocol.ActionSubmitParams{},
	"ActionSubmitResult":                    protocol.ActionSubmitResult{},
	"ActionListParams":                      protocol.ActionListParams{},
	"ActionOffer":                           protocol.ActionOffer{},
	"ActionListResult":                      protocol.ActionListResult{},
	"RequestListParams":                     protocol.RequestListParams{},
	"RequestOffer":                          protocol.RequestOffer{},
	"RequestListResult":                     protocol.RequestListResult{},
	"ProbeListResult":                       protocol.ProbeListResult{},
	"EntrySandboxParams":                    protocol.EntrySandboxParams{},
	"EntrySandboxResult":                    protocol.EntrySandboxResult{},
}

// Messages the SDK decodes (the host sends them); the rest it only sends.
var typescriptInbound = map[string]bool{
	"Payload": true, "Key": true, "Event": true, "AcceptedEvent": true, "Erasure": true, "DisplayLink": true, "Display": true, "Work": true, "WorkCursor": true, "EventsPage": true, "WorksPage": true, "PendingInput": true, "RetryStatus": true,
	"LeaseRef": true, "Authority": true, "HostInfo": true, "InitializeParams": true, "ConnectionEntry": true, "ConfigEntry": true, "ScopeConnections": true, "BindingResource": true,
	"KVState": true, "ConfigureParams": true, "ValidateParams": true, "OperationParams": true, "TaskRunParams": true,
	"CheckRunParams": true, "KVEntry": true, "KVGetResult": true, "KVListResult": true, "EventAcceptResult": true,
	"SecretResolveResult": true, "UnresolvedSecret": true, "SecretUnresolvedResult": true, "ArtifactCreateResult": true, "ArtifactRef": true,
	"Source": true, "Delivery": true, "Scan": true, "IngressPushParams": true, "IngressReconcileParams": true,
	"IngressDeliverResult": true, "WebhookHandleParams": true, "AddressRevealParams": true, "ChoiceListParams": true, "Route": true, "Scope": true, "RouteInput": true,
	"RouteMatchParams": true, "RouteSamplesParams": true, "WorkKindTriggerParams": true, "Emitted": true,
	"EmitCommitParams": true, "SecretServeParams": true, "SecretStoreParams": true, "SecretDeleteParams": true,
	"CredentialVerifyParams": true,
	"BackupTargetParams":     true, "BackupWriteParams": true, "BackupAbortParams": true, "BackupListParams": true, "BackupFilesParams": true, "BackupReadParams": true, "BackupStoredParams": true, "BackupDeleteParams": true,
	"ResourceOwner": true, "SandboxNeeds": true, "SandboxLaunch": true, "SandboxPaths": true, "ContainerRef": true, "ContainerPlan": true, "ContainerPin": true, "ContainerSize": true, "ContainerProviderPlanParams": true, "ContainerProviderCreateParams": true, "ContainerProviderRefParams": true, "ContainerProviderListParams": true, "ContainerProviderForwardParams": true, "ForwardMaterial": true, "ContainerProviderDeliverForwardParams": true, "ContainerProviderPlaceParams": true, "SiteCommand": true, "ContainerProviderSiteRunParams": true, "StoreCommand": true, "StoreResult": true, "ContainerProviderStoreRunParams": true, "ContainerProviderReattachParams": true, "ContainerUse": true,
	"ActionTarget": true, "Caller": true, "WorkActionsParams": true, "WorkActParams": true, "WorkRequestsParams": true, "ViewRenderParams": true, "WorkAnnotateParams": true, "ProbeRunParams": true,
	"Lease": true, "Outcome": true, "Execution": true, "ExecutionContext": true, "RunRequest": true, "ExecutorRunParams": true, "ExecutorWaitParams": true, "ExecutorTargetParams": true, "ExecutorSweepParams": true, "ExecutorKnown": true, "Resource": true, "ResourceResult": true,
	"AcquireSite": true, "ProviderAcquireParams": true, "ProviderLookupParams": true, "ProviderRefreshParams": true, "ProviderReadParams": true, "ProviderInstanceParams": true, "ResourceAccess": true, "ResourceGrant": true, "OwnerStatus": true, "ProviderReconcileParams": true, "ProviderUnsavedParams": true, "SandboxPlan": true, "HeldPath": true, "SandboxProviderPlanParams": true, "SandboxProviderAdoptParams": true, "TunnelRunParams": true,
	"ValidateResult": true, "VersionProbe": true, "ContainerExit": true, "ContainerAttachParams": true, "ContainerAttachSpec": true, "InteractiveLaunchParams": true, "InteractiveLaunchSpec": true,
	"Correlation": true, "TelemetryRecord": true, "TelemetryExportParams": true, "MetricPoint": true, "Metric": true, "TelemetryMetricsParams": true, "AttributeValue": true, "SpanLink": true, "Span": true, "TelemetryTracesParams": true, "TelemetryEvent": true, "RunEnvironmentParams": true,
	"ConfigBaseResult": true, "ConfigEditResult": true, "ConfigDiagnostic": true, "ConfigValidateResult": true, "ConfigTraceSample": true, "ConfigTraceResult": true, "ConfigCandidateParams": true, "SetupRunParams": true, "SetupAnswer": true,
	"Timer": true, "RecurrenceNextParams": true, "DependencyFilterParams": true, "OperationGateParams": true, "WorkAdmitParams": true, "WorkSettleHoldResult": true, "TargetResolveParams": true, "TargetResolveResult": true, "SegmentEndedParams": true, "WorkErasedParams": true, "WorkErasedResult": true, "EventDescribeParams": true, "EventRenderParams": true, "EventRenderResult": true, "ScopeAuthorizeResult": true, "WorkCancelResult": true, "ActionSubmitResult": true, "ActionOffer": true, "ActionListResult": true, "RequestOffer": true, "RequestListResult": true, "ProbeListResult": true, "EntrySandboxResult": true,
}

var (
	// As Prettier lays a message out: the shape, then the open option.
	tsMessage = regexp.MustCompile(`(?m)^export const (\w+) = t\.object\(\n  \{\n((?:.*\n)*?)  \},\n  open,\n\);`)
	tsField   = regexp.MustCompile(`(?m)^    (\w+): (.*)$`)
)

func TestTypeScriptWireMatchesGo(t *testing.T) {
	src, err := os.ReadFile("../sdk/typescript/src/wire.ts")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range tsMessage.FindAllStringSubmatch(string(src), -1) {
		name, body := m[1], m[2]
		if strings.HasPrefix(name, "ArtifactStore") {
			// The artifact provider protocol's messages, which
			// protocol/artifactstore checks against its own types.
			continue
		}
		seen[name] = true
		goValue, ok := typescriptWire[name]
		if !ok {
			t.Errorf("wire.ts message %s names no Go type: add it to typescriptWire", name)
			continue
		}
		fields := jsonFields(reflect.TypeOf(goValue))
		for _, f := range tsField.FindAllStringSubmatch(body, -1) {
			field, schema := f[1], f[2]
			optional := strings.HasPrefix(schema, "t.optional(")
			inner := strings.TrimPrefix(schema, "t.optional(")
			nullable := strings.HasPrefix(inner, "t.nullable(") || strings.HasPrefix(inner, "t.any(")
			g, ok := fields[field]
			switch {
			case !ok:
				t.Errorf("wire.ts %s.%s: %T has no JSON field %q", name, field, goValue, field)
			case !optional && g.omitempty:
				t.Errorf("wire.ts %s.%s is required, but %T omits it when empty: make it t.optional", name, field, goValue)
			case typescriptInbound[name] && !optional && g.nilable && !nullable:
				t.Errorf("wire.ts %s.%s: %T can send it as null: make it t.nullable", name, field, goValue)
			}
		}
	}
	var missing []string
	for name := range typescriptWire {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("typescriptWire names messages wire.ts no longer has: %v", missing)
	}
}

type jsonField struct{ omitempty, nilable bool }

// jsonFields maps a struct's JSON field names to how Go encodes them.
func jsonFields(t reflect.Type) map[string]jsonField {
	out := map[string]jsonField{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			for k, v := range jsonFields(f.Type) {
				out[k] = v
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		kind := f.Type.Kind()
		out[name] = jsonField{
			omitempty: strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"),
			nilable:   kind == reflect.Slice || kind == reflect.Map || kind == reflect.Pointer || kind == reflect.Interface,
		}
	}
	return out
}
