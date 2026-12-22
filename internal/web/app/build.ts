// Builds ../static/view.js, which is committed: the Go build embeds it and
// needs no Node. --check fails when the committed file isn't what the source
// builds, so CI catches one left out of date.
import { readFile, writeFile } from "node:fs/promises";
import { build } from "esbuild";

const out = new URL("../static/view.js", import.meta.url);
const built = await build({
  absWorkingDir: import.meta.dirname,
  entryPoints: ["src/main.tsx"],
  bundle: true,
  minify: true,
  format: "iife",
  jsx: "automatic",
  target: ["es2022"],
  legalComments: "inline",
  charset: "utf8",
  write: false,
});
const text = built.outputFiles[0]!.text;
if (process.argv.includes("--check")) {
  if ((await readFile(out, "utf8").catch(() => "")) !== text) {
    console.error(
      "internal/web/static/view.js is out of date: run npm run build in internal/web/app",
    );
    process.exit(1);
  }
} else {
  await writeFile(out, text);
}
