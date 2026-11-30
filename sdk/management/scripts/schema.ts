// The client's types are generated from the management API's published
// OpenAPI description, which the daemon's own route table generates
// (site/public/openapi/management-v1.json). `npm run generate` rewrites
// src/schema.ts; the tests fail while it is stale.
import { readFile } from "node:fs/promises";
import openapiTS, { astToString } from "openapi-typescript";
import { format } from "prettier";

/** The published description, checked in beside the docs site. */
export const description = new URL(
  "../../../site/public/openapi/management-v1.json",
  import.meta.url,
);

/** The generated module's path. */
export const schemaModule = new URL("../src/schema.ts", import.meta.url);

const header = `// Generated from site/public/openapi/management-v1.json by
// \`npm run generate\`. Do not edit: the daemon's route table is its source.

`;

/** The module the description generates, formatted as the package is. */
export async function renderSchema(): Promise<string> {
  const doc: unknown = JSON.parse(await readFile(description, "utf8"));
  const ast = await openapiTS(doc as Parameters<typeof openapiTS>[0]);
  return format(header + astToString(ast), { parser: "typescript" });
}
