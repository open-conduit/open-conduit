// The package's command. Kept apart from yard.ts so tests can build the
// extension without it taking over stdin and stdout.
//
//   yard-extension [package-manifest | package-certification] [loose]
//   yard-extension fence <names> -- <argv>...
//
// With no mode it is the extension. fence is the sandbox's helper, which a
// fenced launch runs: it starts argv with only the environment variables
// names lists (comma-separated). loose is the negative control: its
// workspace check passes everything, its fence adopts any plan and its
// gate accepts any config, so it must fail resources.workspace,
// sandboxes.policy and tunnels.policy.
import { fixture } from "./fixtures.ts";
import { fence } from "./yard.ts";

const args = process.argv.slice(2);
const self = [process.execPath, process.argv[1]!];
if (args[0] === "fence" && args[1] !== undefined && args[2] === "--") {
  fence(args[1].split(",").filter(Boolean), args.slice(3)).then((code) =>
    process.exit(code),
  );
} else {
  const packaging =
    args[0] === "package-manifest" || args[0] === "package-certification";
  const ext = fixture(packaging ? args.slice(1) : args, self);
  if (ext === undefined) {
    process.stderr.write(`yard-extension: unknown mode ${args.join(" ")}\n`);
    process.exit(2);
  }
  void ext.main(packaging ? [args[0]!] : []);
}
