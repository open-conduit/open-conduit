// The package's certification fixture and its fixture mode, which only
// the integration tests start (integration TestTSWindow): the negative
// control.
//
//   window-extension sloppy
//
// sloppy's recurrence answers occurrences from another source, and its
// target resolver another extension's Event type; the host refuses both.

import { build } from "./window.ts";

/**
 * The certification fixture: a scope with a window that never opens (a
 * change freeze), so the answers don't depend on the time the runner
 * certifies at: its status, a pass refused while it is shut, and a pass
 * for a window the scope doesn't have. The recurrence, filter, gates,
 * targets, segment end and rendering aren't certified (the host's own
 * suites cover their adapters): integration TestTSWindow runs them under a
 * real host.
 */
export const certification = {
  fixture: {
    entries: [
      {
        scope_id: "window-scope",
        type: "window",
        name: "freeze",
        config: { days: [], start: 0, hours: 1, guard: ["github.pr.merge"] },
      },
    ],
    operations: [
      {
        operation: "window.status",
        input: { schema: "window.status.request.v1", data: {} },
        output: {
          schema: "window.status.v1",
          data: { windows: [{ name: "freeze", open: false }], passes: [] },
        },
      },
      {
        operation: "window.pass",
        input: { schema: "window.pass.request.v1", data: { window: "freeze" } },
        error: "window_shut",
      },
      {
        operation: "window.pass",
        input: { schema: "window.pass.request.v1", data: { window: "launch" } },
        error: "unknown_window",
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
        command: ["window-extension", ...args],
      }).certification(certification);
  }
  return undefined;
}
