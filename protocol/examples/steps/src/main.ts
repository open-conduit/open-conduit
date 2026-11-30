// The package's command. Kept apart from steps.ts so tests can build the
// extension without it taking over stdin and stdout.
//
//   steps-extension [package-manifest | package-certification] [hoarding | careless]
//   steps-extension job [careless] <segment dir>
//
// With no mode it is the executor; job runs one segment of an attempt,
// detached (job.ts). The modes are the negative controls (fixtures.ts).
import { fixture } from "./fixtures.ts";
import { job } from "./job.ts";

const args = process.argv.slice(2);
const self = [process.execPath, process.argv[1]!];
if (args[0] === "job" && args.length >= 2) {
  const careless = args[1] === "careless";
  job(args[args.length - 1]!, { keepCalling: careless }).then(
    () => process.exit(0),
    (err: unknown) => {
      process.stderr.write(`steps-extension job: ${String(err)}\n`);
      process.exit(1);
    },
  );
} else {
  const packaging =
    args[0] === "package-manifest" || args[0] === "package-certification";
  const ext = fixture(packaging ? args.slice(1) : args, self);
  if (ext === undefined) {
    process.stderr.write(`steps-extension: unknown mode ${args.join(" ")}\n`);
    process.exit(2);
  }
  void ext.main(packaging ? [args[0]!] : []);
}
