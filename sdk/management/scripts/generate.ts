import { writeFile } from "node:fs/promises";
import { renderSchema, schemaModule } from "./schema.ts";

await writeFile(schemaModule, await renderSchema());
