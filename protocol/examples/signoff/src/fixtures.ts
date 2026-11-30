// The package's fixture modes, which only the integration tests start
// (integration TestTSSignoff*): the negative controls.
//
//   signoff-extension lenient|stray|loose
//
// lenient lets anyone decide, stray shows a button for an action it
// doesn't offer, and loose names an action it doesn't offer on a request;
// each must fail the shared action, panel or request contract.

import { build } from "./signoff.ts";

/** The certification fixture: one scope with a signoff entry, so configure runs on a real entry. */
const certification = {
  fixture: {
    entries: [
      {
        scope_id: "signoff-scope",
        type: "signoff",
        name: "signoff",
        config: { approvers: ["operator:local"] },
      },
    ],
  },
};

/** The extension mode args name, or undefined for an unknown mode. */
export function fixture(args: string[]) {
  const [mode] = args;
  const command = ["signoff-extension", ...args];
  switch (mode) {
    case undefined:
      return build().certification(certification);
    case "lenient":
      return build({ lenient: true, command });
    case "stray":
      return build({ stray: true, command });
    case "loose":
      return build({ loose: true, command });
  }
  return undefined;
}
