import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { createConfig, lint, lintFromString } from "@redocly/openapi-core";
import { description, renderSchema, schemaModule } from "./schema.ts";

// The published description is a valid OpenAPI 3.1 document under
// Redocly's recommended rules.
test("the description validates", async () => {
  const config = await createConfig({ extends: ["recommended"] });
  const problems = await lint({ ref: description.pathname, config });
  const errors = problems.filter((p) => p.severity === "error");
  assert.deepEqual(
    errors.map((p) => `${p.ruleId}: ${p.message} at ${p.location[0]?.pointer}`),
    [],
  );
});

// The negative control: the same rules refuse a document with a dangling
// reference.
test("validation catches a broken description", async () => {
  const config = await createConfig({ extends: ["recommended"] });
  const doc = JSON.parse(await readFile(description, "utf8"));
  doc.paths["/v1/health"].get.responses["200"].content[
    "application/json"
  ].schema.properties.data = { $ref: "#/components/schemas/Missing" };
  const problems = await lintFromString({
    source: JSON.stringify(doc),
    absoluteRef: description.pathname,
    config,
  });
  assert.ok(problems.some((p) => p.severity === "error"));
});

// The client's types are what the description generates now: a route, a
// request field or a response field that changed in the daemon changes the
// description (its own drift test), and then this.
test("src/schema.ts is current", async () => {
  const want = await renderSchema();
  const got = await readFile(schemaModule, "utf8");
  assert.ok(got === want, "src/schema.ts is stale; run npm run generate");
});
