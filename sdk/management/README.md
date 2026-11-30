# @open-conduit/management

A typed client of [Open Conduit](https://github.com/open-conduit/open-conduit)'s management API, the one the CLI, the terminal UI and the web view use. Its types are generated from the API's published [OpenAPI 3.1 description](https://open-conduit.github.io/open-conduit/openapi/management-v1.json), which the daemon's own route table generates, so a route, a request field or a response field that changes changes the types too. A call that leaves out a field the daemon refuses the request without doesn't compile, and each route's success statuses (`200`, `201` or `202`) are in its response types.

```ts
import {
  createManagementClient,
  readTokenFile,
  unwrap,
} from "@open-conduit/management";

// The owner's socket and credential; pass socketPath or baseUrl and a
// token of your own for another daemon or operator.
const client = createManagementClient({ token: await readTokenFile() });

const { work } = await unwrap(
  client.POST("/v1/work", {
    params: { header: { "Idempotency-Key": "triage-42" } },
    body: { scope_id: "eng", kind: "manual.triage", binding: "triage" },
  }),
);
const runs = await unwrap(
  client.GET("/v1/runs", { params: { query: { work_id: work.id } } }),
);
const live = await unwrap(
  client.GET("/v1/runs/{id}/live", {
    params: { path: { id: runs.items[0]!.id } },
  }),
);
```

Every call is [openapi-fetch](https://openapi-ts.dev/openapi-fetch/)'s, typed by the route: it returns `{data, error, response}`, where a success's `data` is the API's `{data: …}` envelope. `unwrap` gives the data or throws a `ManagementError` with the status, `code` and `requestId`. IDs are percent-encoded as one path segment, as the API needs.

- `createManagementClient({token, socketPath?, baseUrl?, subject?, subjectToken?, fetch?})` calls the management socket (`OPEN_CONDUIT_SOCKET`, else `<state>/management.sock`) or, with `baseUrl`, a management listener. `subject` (`KIND:ID`) or `subjectToken` acts for someone signed in to your client, from a credential issued with `act_for`.
- `readTokenFile(path?)` reads an operator credential file, the owner's `<state>/private/operator.token` by default.
- `Schema<"Work">` and the like name the description's schemas.

The [HTTP API reference](https://open-conduit.github.io/open-conduit/reference/http-api/) covers roles, idempotency, cursors and every endpoint.

## Working on it

```sh
npm ci
npm run generate   # rewrite src/schema.ts from the description
npm run typecheck
npm test
```

The tests fail while `src/schema.ts` is stale or the description doesn't validate. `make ts-client-check` (in the repository) runs the client against a daemon. It uses TypeScript 5.9, not the 7 the extension SDK uses: openapi-typescript needs the compiler API, which TypeScript 7 doesn't ship. Node 22.18 or later.
