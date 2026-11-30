// The package's certification fixture and its fixture mode, which only
// the integration tests start (integration TestTSTally): the negative
// control.
//
//   tally-extension sloppy
//
// sloppy writes its run file under a path rather than a plain name and
// captures its scope among an event's properties; the host refuses both.

import { build } from "./tally.ts";

/**
 * The certification fixture: a scope with a tally entry, whose counts
 * start empty, and a call that names no event refused as a bad request.
 * telemetry.export, telemetry.metrics, telemetry.sink and run.environment
 * aren't certified (the host's own suites cover their adapters), and the
 * certifying host doesn't serve telemetry.capture, so tally.mark has no
 * case here: integration TestTSTally runs them under a real host.
 */
export const certification = {
  fixture: {
    entries: [
      {
        scope_id: "tally-scope",
        type: "tally",
        name: "tally",
        config: { label: "ci" },
      },
    ],
    operations: [
      {
        operation: "tally.counts",
        input: { schema: "tally.counts.request.v1", data: {} },
        output: {
          schema: "tally.counts.v1",
          data: { records: {}, events: {} },
        },
      },
      {
        operation: "tally.mark",
        input: { schema: "tally.mark.request.v1", data: {} },
        error: "bad_request",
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
        command: ["tally-extension", ...args],
      }).certification(certification);
  }
  return undefined;
}
