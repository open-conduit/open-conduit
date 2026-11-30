// An extension that provides a secret reference scheme, memvault, the
// daemon's secret store can write to (settings.secret_store.scheme). It
// keeps values in its own memory, so the package runs and certifies with
// no vault, network or credentials, and forgets everything when its process
// stops: a pattern to start a real vault's package from, not a store to
// keep secrets in.

import { extension, SecretRefusal, SecretUnowned } from "@open-conduit/sdk";

/**
 * How the vault misbehaves, for the negative controls in fixtures.ts:
 * ignoring answers a write with a reference but keeps nothing, careless
 * replaces and deletes whoever stored a value.
 */
export interface Defects {
  ignoring?: boolean;
  careless?: boolean;
  /** The manifest's command, which carries a fixture's mode (default memvault-extension). */
  command?: string[];
}

export function build(defects: Defects = {}) {
  // By reference: the value, and the secret store that wrote it.
  const held = new Map<string, { value: string; owner: string }>();

  // A write or delete may touch only what its own secret store wrote, so
  // two installations, or the operator's own tooling, never overwrite each
  // other's values.
  const mine = (reference: string, owner: string) => {
    const was = held.get(reference);
    if (was !== undefined && was.owner !== owner && !defects.careless)
      throw new SecretRefusal(SecretUnowned);
  };

  return extension("memvault", {
    version: "0.1.0",
    ...(defects.command ? { command: defects.command } : {}),
    summary:
      "Example TypeScript extension: a secret reference scheme held in memory.",
  }).secretScheme("memvault", {
    summary: "a value the daemon's secret store wrote to memvault",
    // The host asks only when a slot's authorised consumer needs the value,
    // and shows the operator only the code of a refusal, so the code says
    // what is wrong without the reference or the value.
    serve: ({ reference }) => {
      const v = held.get(reference);
      if (v === undefined) throw new SecretRefusal("not_found");
      return v.value;
    },
    // The reference names the value without carrying it, and is what the
    // daemon writes into config as memvault:<reference>.
    store: ({ name, value, owner }) => {
      const reference = `open-conduit/${name}`;
      mine(reference, owner);
      if (!defects.ignoring) held.set(reference, { value, owner });
      return reference;
    },
    // Deleting what is already gone succeeds, so a retried delete does too.
    delete: ({ reference, owner }) => {
      mine(reference, owner);
      held.delete(reference);
    },
  });
}
