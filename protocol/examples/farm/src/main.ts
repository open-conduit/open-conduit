// The package's command. Kept apart from farm.ts so tests can build the
// extension without it taking over stdin and stdout.
//
//   farm-extension [package-manifest | package-certification] [cleartext]
//   farm-extension run <record> [cleartext]
//   farm-extension call <port file> <host> [cleartext]
//
// With no mode it is the provider. run is the wrapper's helper that starts
// a container's run, and call makes one toolbelt call through a forward as
// a run on a machine does (the forward check's client). cleartext is the
// negative control: its relay falls back to cleartext when the forward
// won't speak mutual TLS, and must fail the forward check.
import { fixture } from "./fixtures.ts";
import { call, run } from "./run.ts";

const args = process.argv.slice(2);
const self = [process.execPath, process.argv[1]!];
if (args[0] === "run" && args[1] !== undefined) {
  run(args[1], args[2] === "cleartext").then(
    (code) => process.exit(code),
    (err: unknown) => {
      process.stderr.write(`farm-extension run: ${String(err)}\n`);
      process.exit(125);
    },
  );
} else if (
  args[0] === "call" &&
  args[1] !== undefined &&
  args[2] !== undefined
) {
  call(args[1], args[2], args[3] === "cleartext").then(
    (body) => process.stdout.write(body),
    (err: unknown) => {
      process.stderr.write(`farm-extension call: ${String(err)}\n`);
      process.exitCode = 1;
    },
  );
} else {
  const packaging =
    args[0] === "package-manifest" || args[0] === "package-certification";
  const ext = fixture(packaging ? args.slice(1) : args, self);
  if (ext === undefined) {
    process.stderr.write(`farm-extension: unknown mode ${args.join(" ")}\n`);
    process.exit(2);
  }
  void ext.main(packaging ? [args[0]!] : []);
}
