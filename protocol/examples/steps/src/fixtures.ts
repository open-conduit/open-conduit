// The package's modes and its certification fixture.
//
//   steps-extension             the executor
//   steps-extension hoarding    a negative control: its sweep releases
//                               nothing, and must fail the state sweep check
//   steps-extension careless    a negative control: its jobs go on calling
//                               the toolbelt after a call parked the run
//
// A job runs as `steps-extension job [careless] <segment dir>`.

import { build } from "./steps.ts";

/**
 * The certification fixture: an attempt that runs one command and
 * finishes (executor.conformance), one held until the runner creates its
 * finish file, taking input once it is ready (executor.inject), and the
 * resource mode binding configs request (executor.resource_mode).
 */
const certification = {
  fixture: {
    executor: {
      executor: "steps",
      config: { data: { steps: [{ run: ["sh", "-c", "echo certified"] }] } },
    },
    inject: {
      executor: "steps",
      config: { data: { steps: [], hold: true } },
      ready_file: "{state}/runs/certify-inject/1/ready",
      finish_file: "{state}/runs/certify-inject/1/finish",
    },
    // The resource mode a binding config requests (executor.resource_mode):
    // the one it names, and the resource config's default without one.
    executor_modes: [
      {
        executor: "steps",
        config: { steps: [], workspace_mode: "fresh" },
        mode: "fresh",
      },
      { executor: "steps", config: { steps: [] } },
    ],
  },
};

/** The extension mode args name, or undefined for an unknown mode. self is the command that runs this package. */
export function fixture(args: string[], self: string[]) {
  const [mode] = args;
  if (args.length > 1) return undefined;
  const job = [...self, "job"];
  switch (mode) {
    case undefined:
      return build({ job }).certification(certification);
    case "careless":
      return build({
        job: [...job, "careless"],
        command: ["steps-extension", "careless"],
      });
    case "hoarding":
      return build({
        job,
        mode: "hoarding",
        command: ["steps-extension", "hoarding"],
      });
  }
  return undefined;
}
