// Toolbelt files by reference (#1047): an operation reads the file its
// call names from the host, only while it serves that call, and hands a
// file back by writing it as an artifact.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Code, ProtocolError } from "./errors.ts";
import { extension, type Extension } from "./extension.ts";
import type { Host } from "./host.ts";
import { MaxChunkBytes } from "./jsonrpc.ts";
import { t } from "./schema.ts";
import { testHost } from "./testing.ts";
import { FileSchema, ToolbeltFile } from "./wire.ts";

function uploader(kept: { host?: Host; file?: ToolbeltFile }): Extension {
  return extension("uploader", { version: "0.1.0" })
    .operation("uploader.send", {
      input: t.object({ file: ToolbeltFile }),
      handler: async ({ file }, { host }) => {
        kept.host = host;
        kept.file = file;
        const content = await host.readFile(file);
        return { size: content.length, first: content[0] };
      },
    })
    .operation("uploader.fetch", {
      input: t.object({ save_to: t.string() }),
      output: FileSchema,
      handler: async ({ save_to }, { host }) => {
        const ref = await host.artifact("text/plain", "a job's log");
        return {
          name: "job.log",
          content_type: "text/plain",
          size: ref.size,
          file: { ...ref, name: "job.log" },
          save_to,
        };
      },
    });
}

test("an operation reads the file its call names, only while it serves the call", async (tt) => {
  const kept: { host?: Host; file?: ToolbeltFile } = {};
  const host = await testHost(uploader(kept));
  tt.after(() => host.close());
  const content = new Uint8Array(MaxChunkBytes * 2 + 7).fill(9);
  const file = host.file("run.tar.gz", "application/gzip", content);
  const out = await host.operation("uploader.send", { file });
  assert.deepEqual(out.output, { size: content.length, first: 9 });
  // Once the call has ended, the same file is refused.
  await assert.rejects(
    kept.host!.readFile(kept.file!),
    (err: unknown) =>
      err instanceof ProtocolError && err.code === Code.Unauthorized,
  );
  // A file the caller never sent is refused before the operation runs.
  await assert.rejects(
    host.operation("uploader.send", {
      file: { id: "forged", size: 3 },
    }),
    (err: unknown) =>
      err instanceof ProtocolError && err.code === Code.Unauthorized,
  );
});

test("an operation hands a file back as an artifact it wrote", async (tt) => {
  const host = await testHost(uploader({}));
  tt.after(() => host.close());
  const out = await host.operation("uploader.fetch", { save_to: "job.log" });
  const f = (out.output as { file: ToolbeltFile }).file;
  assert.equal(new TextDecoder().decode(host.fileData(f)), "a job's log");
});
