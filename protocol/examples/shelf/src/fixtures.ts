// The package's builds: the extension with its backup destination, and
// the artifact store, each in its own mode or a weakened one that only
// the negative controls start (integration TestTSShelf*).
//
//   shelf-extension [corrupting]
//   shelf-extension artifact-provider [losing]
//
// corrupting flips the first byte of every backup read; losing answers an
// artifact commit with a ref but keeps nothing.

import { type ArtifactBackend, extension } from "@open-conduit/sdk";
import { addDestination } from "./destination.ts";
import { backend } from "./store.ts";

/** The argument that makes the executable an artifact provider rather than an extension. */
export const ArtifactProvider = "artifact-provider";

/** The extension a mode names, or undefined for an unknown mode. */
export function build(args: string[]) {
  const [mode] = args;
  if (mode !== undefined && mode !== "corrupting") return undefined;
  const ext = extension("shelf", {
    version: "0.1.0",
    ...(mode ? { command: ["shelf-extension", mode] } : {}),
    summary:
      "Example TypeScript package: a backup destination and an artifact store kept in a directory.",
  });
  return addDestination(ext, { corrupting: mode === "corrupting" });
}

/** The artifact store a mode names, or undefined for an unknown mode. */
export function store(args: string[]): ArtifactBackend | undefined {
  const [mode] = args;
  if (mode !== undefined && mode !== "losing") return undefined;
  return backend({ losing: mode === "losing" });
}
