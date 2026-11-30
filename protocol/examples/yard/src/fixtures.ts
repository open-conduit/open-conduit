// The package's certification fixture and its fixture mode, which only
// the integration tests start (integration TestTSYard): the negative
// control.
//
//   yard-extension loose
//
// loose passes every workspace for a sandbox, adopts any plan and accepts
// any gate config; it must fail resources.workspace, sandboxes.policy and
// tunnels.policy.

import { build } from "./yard.ts";

/**
 * The certification fixture: resource configs and the mode and sandbox
 * answers config check must get (resources.workspace), and a fence and a
 * gate config validate accepts and one it refuses (sandboxes.policy,
 * tunnels.policy).
 */
export const certification = {
  fixture: {
    resources: [
      { type: "yard", config: { mode: "work" }, mode_default: "work" },
      { type: "yard", config: {}, mode: "fresh" },
      {
        type: "yard",
        config: { mode: "shared" },
        mode_default: "shared",
        sandbox_refused: true,
      },
      {
        type: "yard",
        config: { setup: ["make", "deps"] },
        sandbox_refused: true,
      },
    ],
    sandboxes: [
      { type: "yard-fence", config: { write: ["/tmp/out"], env: ["LANG"] } },
      { type: "yard-fence", config: { write: ["out"] }, refused: true },
    ],
    tunnels: [
      { type: "yard-gate", config: {} },
      { type: "yard-gate", config: { bind: "127.0.0.1:0" } },
      { type: "yard-gate", config: { bind: "0.0.0.0:8080" }, refused: true },
      {
        type: "yard-gate",
        config: { public_url: "https://user:secret@hooks.example" },
        refused: true,
      },
    ],
  },
};

/**
 * The extension mode args name, or undefined for an unknown mode. self is
 * the command that runs this package, whose fence mode the fence's plans
 * run.
 */
export function fixture(args: string[], self: string[]) {
  const [mode] = args;
  switch (mode) {
    case undefined:
      return build({ helper: self }).certification(certification);
    case "loose":
      return build({
        helper: self,
        loose: true,
        command: ["yard-extension", ...args],
      }).certification(certification);
  }
  return undefined;
}
