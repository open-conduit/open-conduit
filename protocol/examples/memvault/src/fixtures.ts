// The package's fixture modes, which only the integration tests start
// (integration TestTSMemvaultSecretSuites): the negative controls, and a
// provider scripted to answer one way, so the host's conformance cases can
// run through this SDK and a real process.
//
//   memvault-extension ignoring|careless
//   memvault-extension scripted <script>
//
// A script is JSON: {"value": "..."} serves the value, {"refusal": "code"}
// refuses with code (a value beside it is ignored, as a refusal wins), and
// {"error": "text"} throws an Error with that text. Its scheme is
// fixture-vault, the scheme conformance.SecretHostCases ask about, so the
// package is named fixture.

import { extension, SecretRefusal } from "@open-conduit/sdk";
import { build } from "./vault.ts";

interface Script {
  value?: string;
  refusal?: string;
  error?: string;
}

/** The extension mode args name, or undefined for an unknown mode. */
export function fixture(args: string[]) {
  const [mode, script] = args;
  const command = ["memvault-extension", ...args];
  switch (mode) {
    case undefined:
      return build();
    case "ignoring":
      return build({ ignoring: true, command });
    case "careless":
      return build({ careless: true, command });
    case "scripted": {
      const s = JSON.parse(script ?? "{}") as Script;
      return extension("fixture", { version: "0.1.0", command }).secretScheme(
        "fixture-vault",
        {
          serve: () => {
            if (s.refusal !== undefined) throw new SecretRefusal(s.refusal);
            if (s.error !== undefined) throw new Error(s.error);
            return s.value ?? "";
          },
        },
      );
    }
  }
  return undefined;
}
