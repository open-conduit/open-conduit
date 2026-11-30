// The package's certification fixture and its fixture mode, which only
// the integration tests start (integration TestTSClerk): the negative
// control.
//
//   clerk-extension sloppy
//
// sloppy proposes a pointer without its leading "/", which the host's
// config service refuses.

import { build } from "./clerk.ts";

/**
 * The certification fixture: a scope with a clerk entry, a change request
 * the clerk route opens a clerk.change Work for, and a proposal
 * with an op clerk doesn't know refused before it reaches the host's
 * config service. The certifying host serves no config service, and
 * config.candidate and setup.run aren't certified, so the rest has no case
 * here: integration TestTSClerk runs them under a real host.
 */
export const certification = {
  fixture: {
    entries: [
      {
        scope_id: "clerk-scope",
        type: "clerk",
        name: "clerk",
        config: { approve: ["/scopes/clerk-scope/name"] },
      },
    ],
    routes: [
      {
        handler: "clerk",
        input: {
          event: {
            event: {
              id: "certify-event",
              type: "github.issue.opened",
              source: "github",
              correlation_key: { source: "github", external_id: "issue-12" },
              data: { schema: "github.issue.v1", data: {} },
              received_at: "2026-11-30T00:00:00Z",
            },
            sequence: 1,
          },
          scope: {
            id: "clerk-scope",
            name: "clerk-scope",
            config: {},
            revision: 1,
            created_at: "2026-11-30T00:00:00Z",
            updated_at: "2026-11-30T00:00:00Z",
          },
          route: {
            name: "config",
            handler: "clerk",
            binding: "agent",
            config: {},
          },
        },
        want: {
          match: true,
          create_id: "github/issue-12",
          kind: "clerk.change",
          attach_keys: [{ source: "github", external_id: "issue-12" }],
          display: { title: "Configuration asked for by github.issue.opened" },
          context: {
            schema: "clerk.change.v1",
            data: { request: "github.issue.opened" },
          },
          reason: "a change request",
        },
      },
    ],
    operations: [
      {
        operation: "clerk.propose",
        input: {
          schema: "clerk.propose.request.v1",
          data: { op: "move", pointer: "/scopes", why: "tidy" },
        },
        error: "bad_op",
      },
    ],
  },
};

/** The extension mode args name, or undefined for an unknown mode. */
export function fixture(args: string[]) {
  const [mode] = args;
  switch (mode) {
    case undefined:
      return build().certification(certification);
    case "sloppy":
      return build({
        sloppy: true,
        command: ["clerk-extension", ...args],
      }).certification(certification);
  }
  return undefined;
}
