package runtime

import "context"

type actorKey struct{}

// WithActor returns ctx carrying the principal (kind:id, such as
// "operator:alice") a host-served request was authenticated as. Every
// core.manual Event a Control call accepts under ctx records it as its
// Actor. Only the host sets it, from the credential it checked; nothing a
// request carries can.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFrom is the principal WithActor put on ctx, or "".
func ActorFrom(ctx context.Context) string {
	a, _ := ctx.Value(actorKey{}).(string)
	return a
}

type viaKey struct{}

// WithVia returns ctx carrying the client (kind:id) a host-served request
// came through when it acts for someone else, the actor WithActor carries.
// Every Event a Control call accepts under ctx records it as its Via.
// Only the host sets it, from the credential it checked and the right to
// act for that subject it holds.
func WithVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, viaKey{}, via)
}

// ViaFrom is the client WithVia put on ctx, or "".
func ViaFrom(ctx context.Context) string {
	v, _ := ctx.Value(viaKey{}).(string)
	return v
}

type traceParentKey struct{}

// WithTraceParent returns ctx carrying the W3C traceparent a host-served
// request came with, which every Event a Control call accepts under ctx
// keeps (domain.Event.TraceParent), so the run it starts links to the
// caller's trace. It grants nothing; one that isn't valid is dropped.
func WithTraceParent(ctx context.Context, traceparent string) context.Context {
	return context.WithValue(ctx, traceParentKey{}, traceparent)
}

// TraceParentFrom is the traceparent WithTraceParent put on ctx, or "".
func TraceParentFrom(ctx context.Context) string {
	v, _ := ctx.Value(traceParentKey{}).(string)
	return v
}
