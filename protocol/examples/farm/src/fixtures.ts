// The package's fixture modes, which only the integration tests start
// (integration TestTSFarm): the negative control.
//
//   farm-extension cleartext
//
// cleartext's run helper relays the toolbelt in cleartext when the
// forward won't speak mutual TLS; it must fail the forward check.

import { build } from "./farm.ts";

const image = `registry.example/agent@sha256:${"0".repeat(64)}`;

/**
 * The certification fixture (containers.policy): a binding's container
 * config validate accepts, and two it must refuse.
 */
const certification = {
  fixture: {
    containers: [
      {
        type: "farm",
        config: {
          image,
          write: ["{workspace}"],
          provider: { machines: ["m1", "m2"], forward: "10.0.0.5" },
        },
      },
      {
        type: "farm",
        config: { image, provider: { machines: [] } },
        refused: true,
      },
      {
        type: "farm",
        config: { image, provider: { machines: ["m1"], forward: "8.8.8.8" } },
        refused: true,
      },
    ],
  },
};

/**
 * The extension mode args name, or undefined for an unknown mode. self is
 * the command that runs this package, whose run is the wrapper's helper.
 */
export function fixture(args: string[], self: string[]) {
  const [mode] = args;
  switch (mode) {
    case undefined:
      return build({ helper: self }).certification(certification);
    case "cleartext":
      return build({
        helper: [...self],
        cleartext: true,
        command: ["farm-extension", ...args],
      });
  }
  return undefined;
}
