// Generated from site/public/openapi/management-v1.json by
// `npm run generate`. Do not edit: the daemon's route table is its source.

export interface paths {
  "/v1/addresses": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/addresses */
    get: operations["listAddresses"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/addresses/{id}/reveal": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/addresses/{id}/reveal */
    post: operations["revealAddress"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/artifacts": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/artifacts */
    get: operations["listArtifacts"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/artifacts/{id}/content": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/artifacts/{id}/content */
    get: operations["artifactContent"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/audit": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/audit */
    get: operations["audit"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/auth/issuers": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/auth/issuers */
    get: operations["listIssuersRoute"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/auth/issuers/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    /** PUT /v1/auth/issuers/{id} */
    put: operations["putIssuer"];
    post?: never;
    /** DELETE /v1/auth/issuers/{id} */
    delete: operations["deleteIssuer"];
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/auth/operators": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/auth/operators */
    get: operations["listOperators"];
    put?: never;
    /** POST /v1/auth/operators */
    post: operations["addOperator"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/auth/revoke": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/auth/revoke */
    post: operations["revoke"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/auth/rotate": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/auth/rotate */
    post: operations["rotate"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/backups": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/backups */
    post: operations["requestBackup"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/backups/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/backups/{id} */
    get: operations["getBackup"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/capacity": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/capacity */
    get: operations["capacity"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/config */
    get: operations["config"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/apply": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/config/apply */
    post: operations["applyConfig"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/export": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/config/export */
    get: operations["exportConfig"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/includes/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/config/includes/{id} */
    get: operations["getInclude"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/includes/{id}/apply": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/config/includes/{id}/apply */
    post: operations["applyInclude"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/includes/{id}/validate": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/config/includes/{id}/validate */
    post: operations["validateInclude"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/config/validate": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/config/validate */
    post: operations["validateConfig"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/doctor": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/doctor */
    get: operations["doctor"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/drain": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/drain */
    get: operations["drainStatus"];
    put?: never;
    /** POST /v1/drain */
    post: operations["drainBegin"];
    /** DELETE /v1/drain */
    delete: operations["drainEnd"];
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/events": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/events */
    get: operations["listEvents"];
    put?: never;
    /** POST /v1/events */
    post: operations["postEvent"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/events/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/events/{id} */
    get: operations["getEvent"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/events/{id}/reroute": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/events/{id}/reroute */
    post: operations["rerouteEvent"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/events/{id}/route": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/events/{id}/route */
    get: operations["eventRoute"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/events/{id}/skip": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/events/{id}/skip */
    post: operations["skipEvent"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/executions": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/executions */
    get: operations["listExecutions"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/executions/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/executions/{id} */
    get: operations["getExecution"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/executions/{id}/cancel": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/executions/{id}/cancel */
    post: operations["cancelExecution"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/extensions": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/extensions */
    get: operations["listExtensions"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/health": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/health */
    get: operations["health"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/pages": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/pages */
    get: operations["listPages"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/plan-usage": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/plan-usage */
    get: operations["planUsage"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/portability": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/portability */
    get: operations["portability"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/probes/{probe}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The probe's full name: its extension's, a dot and its own, such as mcp.server. */
        probe: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/probes/{probe} */
    post: operations["runProbe"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/quiescence": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/quiescence */
    get: operations["quiescence"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/quiescence/stop": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/quiescence/stop */
    post: operations["stopIfQuiescent"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/releases/install": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/releases/install */
    post: operations["installRelease"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/runs": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/runs */
    get: operations["listRuns"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/runs/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/runs/{id} */
    get: operations["getRun"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/runs/{id}/live": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/runs/{id}/live */
    get: operations["liveRun"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/schema": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/schema */
    get: operations["schema"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/scopes */
    get: operations["listScopes"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/scopes/{id} */
    get: operations["getScope"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/actions": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/scopes/{id}/actions */
    get: operations["listScopeActions"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/actions/{provider}/{action}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The action provider: an extension's name. */
        provider: string;
        /** @description The action's ID. */
        action: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/scopes/{id}/actions/{provider}/{action} */
    post: operations["invokeScopeAction"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/extensions/{type}/{name}/choices/{field}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The extension entry's type, as the scope's config has it. */
        type: string;
        /** @description The extension entry's name in the scope. */
        name: string;
        /** @description The field at the top level of the entry's config. */
        field: string;
      };
      cookie?: never;
    };
    /** GET /v1/scopes/{id}/extensions/{type}/{name}/choices/{field} */
    get: operations["listChoices"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/panels": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/scopes/{id}/panels */
    get: operations["listScopePanels"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/reconcile": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/scopes/{id}/reconcile */
    post: operations["reconcileScope"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/route/samples": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/scopes/{id}/route/samples */
    get: operations["routeSamples"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/scopes/{id}/route/trace": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/scopes/{id}/route/trace */
    post: operations["traceRoute"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/secrets": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/secrets */
    get: operations["listSecrets"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/secrets/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    /** PUT /v1/secrets/{id} */
    put: operations["putSecret"];
    post?: never;
    /** DELETE /v1/secrets/{id} */
    delete: operations["deleteSecret"];
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/secrets/{id}/refresh": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/secrets/{id}/refresh */
    post: operations["refreshSecret"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/sign-ins": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/sign-ins */
    get: operations["listSignIns"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/sign-ins/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/sign-ins/{id} */
    post: operations["startSignIn"];
    /** DELETE /v1/sign-ins/{id} */
    delete: operations["forgetSignIn"];
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/sign-ins/{id}/complete": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/sign-ins/{id}/complete */
    post: operations["completeSignIn"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/usage": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/usage */
    get: operations["usage"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/waits": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/waits */
    get: operations["listWaits"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/waits/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/waits/{id} */
    get: operations["getWait"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/work */
    get: operations["listWork"];
    put?: never;
    /** POST /v1/work */
    post: operations["postWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/facets": {
    parameters: {
      query?: never;
      header?: never;
      path?: never;
      cookie?: never;
    };
    /** GET /v1/work/facets */
    get: operations["workFacets"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id} */
    get: operations["getWork"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/actions": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/actions */
    get: operations["listWorkActions"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/actions/{provider}/{action}": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The action provider: an extension's name. */
        provider: string;
        /** @description The action's ID. */
        action: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/actions/{provider}/{action} */
    post: operations["invokeWorkAction"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/attach": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/attach */
    post: operations["attachWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/cancel": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/cancel */
    post: operations["cancelWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/clear-continuity": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/clear-continuity */
    post: operations["clearContinuity"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/config-candidate": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/config-candidate */
    get: operations["configCandidate"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/container-attach": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/container-attach */
    post: operations["containerAttach"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/container-detach": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/container-detach */
    post: operations["containerDetach"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/continuity": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/continuity */
    get: operations["workContinuity"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/erase": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/erase */
    post: operations["eraseWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/flow": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/flow */
    get: operations["workFlow"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/hold": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/hold */
    post: operations["holdWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/interrupt": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/interrupt */
    post: operations["interruptWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/panels": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/panels */
    get: operations["listWorkPanels"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/rebind": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/rebind */
    post: operations["rebindWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/release": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/release */
    post: operations["releaseWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/retry": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/retry */
    post: operations["retryWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/terminal": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    /** GET /v1/work/{id}/terminal */
    get: operations["openTerminal"];
    put?: never;
    post?: never;
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
  "/v1/work/{id}/wake": {
    parameters: {
      query?: never;
      header?: never;
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    get?: never;
    put?: never;
    /** POST /v1/work/{id}/wake */
    post: operations["wakeWork"];
    delete?: never;
    options?: never;
    head?: never;
    patch?: never;
    trace?: never;
  };
}
export type webhooks = Record<string, never>;
export interface components {
  schemas: {
    Acted: {
      event: components["schemas"]["Event"];
      message: string;
    };
    Action: {
      awaited?: boolean;
      choices?: string[];
      id: string;
      label: string;
      opening?: string;
      /** @description A regular expression (RE2) the whole of any input the action takes matches. An action without one may take any input. */
      pattern?: string;
      prompt?: string;
      provider: string;
      secret?: string;
    };
    ActionRequest: {
      input?: string;
      /** @description An opening message, for an action that takes one (its opening is set): at most 8192 characters (Unicode code points). */
      opening?: string;
    };
    Actions: {
      actions: components["schemas"]["Action"][];
    };
    AddOperatorRequest: {
      act_for?: string;
      for_host?: boolean;
      grants?: components["schemas"]["GrantInput"][];
      name: string;
      role?: string;
      ttl?: string;
    } & (
      | {
          role: string;
        }
      | {
          grants: components["schemas"]["GrantInput"][];
        }
    );
    Address: {
      extension: string;
      name?: string;
      path?: string;
      scope_id: string;
      secret: boolean;
      senders?: components["schemas"]["AddressSender"][];
      source: string;
      url?: string;
    };
    AddressSender: {
      id: string;
      /** Format: date-time */
      since?: string;
    };
    Addresses: {
      items: components["schemas"]["Address"][];
      next_cursor: string;
      unavailable: string[];
    };
    Annotation: {
      name: string;
      source: string;
      value: string;
    };
    AppliedConfig: {
      generation: string;
      hash: string;
    };
    ApplyConfigRequest: {
      candidate_hash: string;
      /** @description Any JSON value. */
      config?: unknown;
      config_text?: string;
      expected_generation: string;
    } & (
      | {
          /** @description Any JSON value. */
          config: unknown;
        }
      | {
          config_text: string;
        }
    );
    ApplyIncludeRequest: {
      expected_hash: string;
      /** @description Any JSON value. */
      fragment?: unknown;
      fragment_text?: string;
    } & (
      | {
          /** @description Any JSON value. */
          fragment: unknown;
        }
      | {
          fragment_text: string;
        }
    );
    Artifact: {
      execution_id?: string;
      id: string;
      media_type?: string;
      segment?: number;
      sha256?: string;
      /** Format: int64 */
      size: number;
      work_id?: string;
    };
    ArtifactList: {
      items: components["schemas"]["Artifact"][];
      next_cursor: string;
    };
    Attach: {
      at: string;
      cpus?: number;
      daemon: string;
      digest: string;
      id: string;
      image: string;
      memory?: string;
      summary?: string;
    };
    AttachCommand: {
      argv: string[];
      dir: string;
      executor: string;
      work_id: string;
    };
    Audit: {
      action: string;
      actor?: string;
      at: string;
      detail?: {
        [key: string]: string;
      };
      event_id?: string;
      hash: string;
      outcome: string;
      prev?: string;
      sequence: string;
      target?: string;
      via?: string;
    };
    AuditPage: {
      next_after: string;
      records: components["schemas"]["Audit"][];
    };
    Authorization: {
      connections: string[];
      file_scopes?: string[];
      operations: string[];
      read_scopes: string[];
    };
    Backup: {
      bundle: string;
      destinations: components["schemas"]["BackupDestination"][];
      problem?: string;
      /** Format: date-time */
      retry_at?: string;
      state: string;
      superseded_by?: string;
    };
    BackupDestination: {
      landed: boolean;
      name: string;
      problem?: string;
    };
    Binding: {
      executor: string;
      name: string;
      requires: components["schemas"]["Requires"];
    };
    Capacity: {
      pools: components["schemas"]["Pool"][];
    };
    Change: {
      /** @description Any JSON value. */
      after?: unknown;
      approve?: string;
      /** @description Any JSON value. */
      before?: unknown;
      edits: components["schemas"]["Edit"][];
      id: string;
      op: string;
      pointer: string;
      problems?: string[];
      reject?: string;
      state: string;
      title?: string;
      why?: string;
    };
    Check: {
      code: string;
      data?: components["schemas"]["Payload"];
      detail?: string;
      items?: string[];
      name: string;
      status: string;
    };
    Choice: {
      name: string;
      private: boolean;
      value: string;
    };
    Choices: {
      items: components["schemas"]["Choice"][];
      truncated: boolean;
    };
    Config: {
      connections: components["schemas"]["Connection"][];
      generation: string;
      hash: string;
      scopes: components["schemas"]["ConfigScope"][];
    };
    ConfigBinding: {
      connection?: string;
      executor: string;
      grants?: components["schemas"]["Grant"][];
      name: string;
      operations: string[];
      requires: components["schemas"]["Requires"];
      resource?: string;
      resource_settings?: components["schemas"]["Setting"][];
      settings: components["schemas"]["Setting"][];
    };
    ConfigCandidate: {
      approve_all?: string;
      base_generation: string;
      /** @description The hash POST /v1/config/apply takes with it. Only for a caller with the admin role, and only while ready. */
      candidate_hash?: string;
      changes: components["schemas"]["Change"][];
      /** @description The config to apply, as POST /v1/config/apply takes it. Only for a caller with the admin role, and only while ready. */
      config_text?: string;
      /** @description The unfinished Work that applying the config ends, because it moves the entry each came from to another scope. Only for a caller with the admin role, and only while ready. */
      ends_work?: components["schemas"]["EndedWork"][];
      /** @description Whether the approved changes make a config that can be applied, which needs admin. */
      ready: boolean;
      /** @description The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the config moves the entry that reads it to another scope. Each is told. Only for a caller with the admin role, and only while ready. */
      unheard_work?: components["schemas"]["UnheardWork"][];
      validate?: string;
    };
    ConfigExtension: {
      connection?: string;
      entries?: components["schemas"]["Entry"][];
      ingress: boolean;
      name: string;
      settings: components["schemas"]["Setting"][];
      type: string;
    };
    ConfigRoute: {
      active_policy: string;
      binding: string;
      detail?: string;
      handler: string;
      name: string;
    };
    ConfigScope: {
      authorization: components["schemas"]["Authorization"];
      bindings: components["schemas"]["ConfigBinding"][];
      enabled: boolean;
      extensions: components["schemas"]["ConfigExtension"][];
      id: string;
      name: string;
      parent_id?: string;
      routes: components["schemas"]["ConfigRoute"][];
      source?: string;
    };
    Connection: {
      id: string;
      type: string;
    };
    Container: {
      cpus?: number;
      daemon: string;
      digest: string;
      id: string;
      image: string;
      memory?: string;
      summary?: string;
    };
    ContainerAttachment: {
      argv: string[];
      env?: string[];
      ref: string;
    };
    ContainerDetachRequest: {
      ref: string;
    };
    Continuity: {
      executor: string;
      outputs: components["schemas"]["LiveOutput"][];
      work_id: string;
    };
    ControlRequest: {
      expected_revision?: string;
      reason?: string;
    };
    CreatedWork: {
      event_id: string;
      work: components["schemas"]["Work"];
    };
    Detached: {
      ref: string;
      removed: boolean;
      work_id: string;
    };
    Display: {
      links?: components["schemas"]["Link"][];
      ref?: string;
      requester?: string;
      title?: string;
    };
    Doctor: {
      checks: components["schemas"]["Check"][];
      state: string;
    };
    DrainBeginRequest: {
      reason?: string;
    };
    DrainScope: {
      active_waits: number;
      blocking_work?: string[];
      id: string;
      in_flight: number;
      parked: number;
    };
    DrainStatus: {
      blocking: components["schemas"]["QuiescenceReason"][];
      carried: components["schemas"]["QuiescenceReason"][];
      draining: boolean;
      reason?: string;
      safe_to_move: boolean;
      scopes: components["schemas"]["DrainScope"][];
      /** Format: date-time */
      since?: string;
    };
    Edit: {
      /** @description Any JSON value. */
      after?: unknown;
      /** @description Any JSON value. */
      before?: unknown;
      op: string;
      pointer: string;
    };
    EndedWork: {
      scope_id: string;
      /** @description The namespace of the source the Work came from. */
      source: string;
      work_id: string;
    };
    Entry: {
      detail?: string;
      name: string;
    };
    EraseWorkRequest: {
      /** @description Erase the Events that other Work holds too. Without it, a Work with any is refused and nothing is erased. */
      shared?: boolean;
    };
    Erased: {
      at: string;
      by: string;
    };
    ErasedWork: {
      at: string;
      by: string;
      done_at?: string;
      not_asked?: string[];
      state: string;
      waiting?: string[];
      work_id: string;
    };
    Erasure: {
      at: string;
      by: string;
      done_at?: string;
      state: string;
      waiting?: string[];
    };
    Error: {
      error: {
        /** @description A stable code, such as `not_found`. */
        code: string;
        /** @description More about the failure: for `invalid_config`, each diagnostic's `path`, `code` and `message`. */
        details?: unknown;
        message: string;
        /** @description The response's `X-Request-Id`. */
        request_id: string;
      };
    };
    Event: {
      actor?: string;
      causation_id?: string;
      correlation_key?: components["schemas"]["Key"];
      data?: components["schemas"]["Payload"];
      delivery_id: string;
      disposition?: string;
      erased?: components["schemas"]["Erased"];
      execution_id?: string;
      id: string;
      occurred_at: string;
      received_at: string;
      routed: boolean;
      routed_work_id?: string;
      scope_id?: string;
      sequence: string;
      source: string;
      type: string;
      via?: string;
      work_id?: string;
    };
    EventControl: {
      event_id: string;
      routed_event_id: string;
    };
    EventDescription: {
      author?: string;
      links?: components["schemas"]["Link"][];
      speaker?: string;
      summary: string;
      text?: string;
    };
    EventRoute: {
      attempts?: number;
      binding?: string;
      display_refused?: string;
      disposition?: string;
      error?: string;
      event_id: string;
      generation?: string;
      handler_reason?: string;
      policy?: string;
      reason?: string;
      refusals?: components["schemas"]["RouteRefusal"][];
      route?: string;
      routed: boolean;
      routed_work_id?: string;
      scope_id?: string;
      type: string;
    };
    EventWith: {
      actor?: string;
      causation_id?: string;
      correlation_key?: components["schemas"]["Key"];
      data?: components["schemas"]["Payload"];
      delivery_id: string;
      description?: components["schemas"]["EventDescription"];
      disposition?: string;
      erased?: components["schemas"]["Erased"];
      execution_id?: string;
      id: string;
      occurred_at: string;
      received_at: string;
      route?: components["schemas"]["EventRoute"];
      routed: boolean;
      routed_work_id?: string;
      scope_id?: string;
      sequence: string;
      source: string;
      type: string;
      via?: string;
      work_id?: string;
    };
    EventWithList: {
      items: components["schemas"]["EventWith"][];
      next_cursor: string;
    };
    Execution: {
      artifacts: components["schemas"]["Artifact"][];
      attempt: number;
      created_at: string;
      erased?: components["schemas"]["Erased"];
      executor_binding: string;
      finished_at?: string;
      id: string;
      lease: components["schemas"]["Lease"];
      outcome?: components["schemas"]["Outcome"];
      revision: string;
      scope_id?: string;
      started_at?: string;
      state: string;
      trace_id?: string;
      trigger_id: string;
      updated_at: string;
      work_id: string;
    };
    ExecutionControl: {
      event_id: string;
      execution_id: string;
      work_id: string;
    };
    ExecutionList: {
      items: components["schemas"]["Execution"][];
      next_cursor: string;
    };
    ExportedConfig: {
      config_text: string;
      generation: string;
      hash: string;
      path: string;
    };
    Extension: {
      name: string;
      running: boolean;
      title: string;
      version?: string;
    };
    Extensions: {
      extensions: components["schemas"]["Extension"][];
    };
    Field: {
      name: string;
      value: string;
    };
    Flow: {
      boxes: components["schemas"]["FlowBox"][];
      left_out?: number;
      links: components["schemas"]["FlowLink"][];
      work_id: string;
    };
    FlowBox: {
      after?: components["schemas"]["FlowReason"][];
      asked_by?: string;
      detail?: string;
      ended_at?: string;
      erased?: boolean;
      for_person?: boolean;
      here?: boolean;
      hidden?: boolean;
      id: string;
      links?: components["schemas"]["Link"][];
      ref?: string;
      scope_id?: string;
      scope_name?: string;
      stage: number;
      started_at?: string;
      state: string;
      title?: string;
      words?: string[];
      work_ids?: string[];
    };
    FlowLink: {
      for?: string;
      from: string;
      kind: string;
      to: string;
    };
    FlowReason: {
      kind: string;
      text?: string;
    };
    ForgottenSignIn: {
      forgotten: boolean;
      name: string;
    };
    Grant: {
      label?: string;
      name: string;
      operations: string[];
    };
    GrantInput: {
      role: string;
      scope: string;
    };
    GroupGrant: {
      group: string;
      role: string;
      scope: string;
    };
    GroupGrantInput: {
      group: string;
      role: string;
      scope: string;
    };
    Health: {
      components: {
        [key: string]: string;
      };
      config_generation: string;
      instance_id: string;
      state: string;
      version: string;
    };
    Hold: {
      account?: string;
      at: string;
      capacity?: string;
      carry_on?: string[];
      detail?: string;
      ends_at?: string;
      event_id: string;
      kind?: string;
      reason?: string;
      resets_at?: string;
      until?: string;
    };
    Include: {
      fragment_text: string;
      generation: string;
      hash: string;
      name: string;
      parent: string;
    };
    InstallReleaseRequest: {
      version: string;
    };
    InstalledRelease: {
      version: string;
    };
    IssuedOperator: {
      act_for?: string;
      expires_at?: string;
      grants: components["schemas"]["ManagementGrant"][];
      name: string;
      role: string;
      token: string;
      token_id: string;
    };
    Issuer: {
      /** @description Any JSON value. */
      config: unknown;
      created_at: string;
      grants: components["schemas"]["GroupGrant"][];
      groups: {
        [key: string]: string;
      };
      id: string;
      type: string;
      updated_at: string;
    };
    Issuers: {
      issuers: components["schemas"]["Issuer"][];
    };
    Key: {
      external_id: string;
      source: string;
    };
    KeyIn: {
      external_id: string;
      source: string;
    };
    LaunchPhase: {
      /** Format: int64 */
      duration_ms: number;
      ended_at?: string;
      name: string;
      outcome?: string;
      started_at: string;
      step?: string;
    };
    Lease: {
      epoch: string;
      expires_at?: string;
      owner?: string;
    };
    Link: {
      label: string;
      url: string;
    };
    LiveOutput: {
      content: string;
      media_type: string;
      name: string;
      /** Format: int64 */
      size: number;
    };
    LiveRun: {
      outputs: components["schemas"]["LiveOutput"][];
      run_id: string;
    };
    Loss: {
      at: string;
      reason: string;
      ref: string;
      site: string;
      summary?: string;
    };
    ManagementGrant: {
      role: string;
      scope: string;
    };
    Match: {
      keys: components["schemas"]["Key"][];
      types: string[];
    };
    Message: {
      /** Format: date-time */
      at?: string;
      author?: string;
      choices?: string[];
      chosen?: string;
      from: string;
      label?: string;
      own?: boolean;
      text: string;
    };
    NoBody: Record<string, never>;
    Operator: {
      act_for?: string;
      created_at: string;
      expires_at?: string;
      for_host?: boolean;
      grants: components["schemas"]["ManagementGrant"][];
      name: string;
      revoked_at?: string;
      role: string;
      token_id: string;
    };
    Operators: {
      operators: components["schemas"]["Operator"][];
    };
    Outcome: {
      data?: components["schemas"]["Payload"];
      kind: string;
      summary?: string;
    };
    Page: {
      compose?: string[];
      entry: string;
      extension: string;
      id: string;
      proposes_config: boolean;
      route?: string;
      start: string;
      summary?: string;
      title: string;
      work_kind: string;
    };
    Pages: {
      pages: components["schemas"]["Page"][];
    };
    Panel: {
      id: string;
      provider: string;
      sections: components["schemas"]["Section"][];
      title: string;
    };
    Panels: {
      panels: components["schemas"]["Panel"][];
    };
    Payload: {
      /** @description Any JSON value. */
      data?: unknown;
      schema?: string;
    };
    PayloadIn: {
      /** @description Any JSON value. */
      data: unknown;
      /** @description What the data is: a name with a namespace before a dot, such as operator.task.v1. */
      schema: string;
    };
    PlanAccount: {
      account: string;
      agent: string;
      bindings: components["schemas"]["PlanBinding"][];
      executor: string;
      read_at: string;
      windows: components["schemas"]["PlanWindow"][];
    };
    PlanBinding: {
      name: string;
      scope_id: string;
    };
    PlanUsage: {
      accounts: components["schemas"]["PlanAccount"][];
    };
    PlanWindow: {
      class?: string;
      id: string;
      /** Format: int64 */
      length_seconds?: number;
      name: string;
      resets_at?: string;
      used_percent?: number;
    };
    Pool: {
      ceiling?: number;
      in_use: number;
      limit: number;
      name: string;
      setting?: string;
      waiting: number;
    };
    Portability: {
      directories: components["schemas"]["PortableDirectory"][];
      drain: components["schemas"]["DrainStatus"];
      packages: components["schemas"]["PortablePackage"][];
      paths: components["schemas"]["PortablePath"][];
      portable: boolean;
      secrets: components["schemas"]["PortableSecret"][];
      unchecked?: string[];
      workspaces: components["schemas"]["PortableWorkspace"][];
    };
    PortableDirectory: {
      name: string;
      why: string;
    };
    PortablePackage: {
      name: string;
      version?: string;
    };
    PortablePath: {
      path: string;
      value: string;
    };
    PortableSecret: {
      path: string;
      scheme: string;
    };
    PortableWorkspace: {
      kept: string;
      mode?: string;
      path?: string;
      provider: string;
      ref: string;
      site?: string;
    };
    PostEventRequest: {
      causation_id?: string;
      correlation_key?: components["schemas"]["KeyIn"];
      data?: components["schemas"]["PayloadIn"];
      delivery_id: string;
      scope_id: string;
      type: string;
      work_id?: string;
    };
    PostWorkRequest: {
      binding: string;
      context?: components["schemas"]["PayloadIn"];
      correlation_keys?: components["schemas"]["KeyIn"][];
      /** @description What kind of Work it is: a name with a namespace before a dot, such as manual.task. */
      kind: string;
      parent_id?: string;
      scope_id: string;
    };
    ProbeRequest: {
      /** @description The probe's arguments, by name. */
      args?: {
        [key: string]: string;
      };
      /** @description The scope a connection argument is used in, which must be granted the connection. */
      scope_id?: string;
      /** @description Secrets for a probe that takes them: a name the arguments use, to a reference such as stored:crm_token. Never a value. */
      secrets?: {
        [key: string]: string;
      };
    };
    ProbeResult: {
      /** @description The command the probe stands for. */
      command?: string;
      /** @description What the probe found. Its shape is the probe's own. */
      output: unknown;
    };
    PutIssuerRequest: {
      /** @description Any JSON value. */
      config?: unknown;
      grants?: components["schemas"]["GroupGrantInput"][];
      groups?: {
        [key: string]: string;
      };
      type: string;
    };
    PutSecretRequest: {
      store?: string;
      value: string;
    };
    Quiescence: {
      last_stop?: components["schemas"]["QuiescenceStopRecord"];
      next?: string;
      obligations: components["schemas"]["QuiescenceObligation"][];
      package_tasks: components["schemas"]["QuiescenceTask"][];
      process_bound: components["schemas"]["QuiescenceDuty"][];
      quiescent: boolean;
      reasons: components["schemas"]["QuiescenceReason"][];
      startup?: components["schemas"]["QuiescenceStartup"];
      /** Format: date-time */
      until?: string;
    };
    QuiescenceDuty: {
      duty: string;
      why: string;
    };
    QuiescenceObligation: {
      /** Format: date-time */
      due: string;
      duty: string;
      /** Format: date-time */
      latest: string;
    };
    QuiescenceReason: {
      code: string;
      count: number;
    };
    QuiescenceStartup: {
      /** Format: date-time */
      at: string;
      /** Format: int64 */
      first_pass_ms: number;
      /** Format: int64 */
      listening_ms: number;
    };
    QuiescenceStop: {
      quiescence: components["schemas"]["Quiescence"];
      record?: components["schemas"]["QuiescenceStopRecord"];
      stopped: boolean;
    };
    QuiescenceStopRecord: {
      instance: string;
      next?: string;
      obligations: components["schemas"]["QuiescenceObligation"][];
      package_tasks: components["schemas"]["QuiescenceTask"][];
      /** Format: date-time */
      stopped_at: string;
      /** Format: date-time */
      until?: string;
    };
    QuiescenceTask: {
      /** Format: int64 */
      every_seconds: number;
      /** Format: date-time */
      next_due?: string;
      sleeping?: boolean;
      task: string;
    };
    ReasonRequest: {
      reason?: string;
    };
    RebindWorkRequest: {
      binding: string;
      expected_revision?: string;
      reason?: string;
    };
    Rebound: {
      binding: string;
      event_id: string;
      work_id: string;
    };
    Reconcile: {
      event_id: string;
      scope_id: string;
      sources: string[];
    };
    ReconcileScopeRequest: {
      expected_revision?: string;
    };
    RefreshedSecret: {
      name: string;
      refreshed: boolean;
    };
    Release: {
      ahead_of?: number;
      event_id: string;
      work_id: string;
    };
    RemovedIssuer: {
      id: string;
    };
    RemovedSecret: {
      name: string;
      removed: boolean;
    };
    Requires: {
      inject: boolean;
      interrupt: boolean;
      resume: boolean;
      toolbelt?: string;
      workspace: boolean;
    };
    Retention: {
      content_released: boolean;
      expired_at?: string;
      state: string;
    };
    Retry: {
      blocked: boolean;
      blocked_reason?: string;
      eligible_at?: string;
      exhausted: boolean;
      failure_count: number;
    };
    RevealAddressRequest: {
      name?: string;
    };
    RevokeRequest: {
      reason?: string;
      token_id: string;
    };
    Revoked: {
      revoked_at: string;
      token_id: string;
    };
    RotateRequest: {
      expected_token_id: string;
    };
    Rotated: {
      token: string;
      token_id: string;
    };
    Route: {
      active_policy: string;
      binding: string;
      handler: string;
      name: string;
    };
    RouteEffect: {
      binding?: string;
      detail: string;
      kind: string;
      work_id?: string;
    };
    RouteRefusal: {
      reason?: string;
      route: string;
    };
    RouteSample: {
      correlation_key?: components["schemas"]["Key"];
      data?: components["schemas"]["Payload"];
      handler: string;
      id: string;
      route: string;
      source?: string;
      title: string;
      type: string;
      work_id?: string;
    };
    RouteSamples: {
      items: components["schemas"]["RouteSample"][];
    };
    RouteStep: {
      binding?: string;
      handler: string;
      reason?: string;
      route: string;
      verdict: string;
    };
    RouteTrace: {
      also?: components["schemas"]["RouteEffect"][];
      effect: components["schemas"]["RouteEffect"];
      generation: string;
      routes: components["schemas"]["RouteStep"][];
      scope_id: string;
      work?: components["schemas"]["Work"];
    };
    Run: {
      /** Format: int64 */
      active_ms?: number;
      artifacts: components["schemas"]["Artifact"][];
      attaches?: components["schemas"]["Attach"][];
      attempt: number;
      config_generation?: string;
      created_at: string;
      current_trigger?: components["schemas"]["Trigger"];
      deadline?: string;
      dropped_artifacts?: string[];
      /** Format: int64 */
      duration_ms?: number;
      erased?: components["schemas"]["Erased"];
      executor?: string;
      executor_binding: string;
      finished_at?: string;
      id: string;
      inputs: number;
      interrupt?: components["schemas"]["Trigger"];
      interrupt_event_id?: string;
      launch_state?: string;
      lease: components["schemas"]["Lease"];
      losses?: components["schemas"]["Loss"][];
      outcome?: components["schemas"]["Outcome"];
      resource_excluded: boolean;
      retention: components["schemas"]["Retention"];
      retry?: components["schemas"]["Retry"];
      revision: string;
      scope_id?: string;
      segments?: components["schemas"]["Segment"][];
      segments_dropped?: number;
      started_at?: string;
      state: string;
      trace_id?: string;
      trigger?: components["schemas"]["Trigger"];
      trigger_id: string;
      updated_at: string;
      usage?: components["schemas"]["Usage"];
      wait_id?: string;
      wake_event_id?: string;
      work_id: string;
      work_kind: string;
      work_state: string;
      workspace?: components["schemas"]["Workspace"];
    };
    RunList: {
      items: components["schemas"]["Run"][];
      next_cursor: string;
    };
    Sandbox: {
      digest: string;
      summary?: string;
    };
    Schema: {
      api_version: string;
      contract_version: string;
      event_types: string[];
      operations: string[];
    };
    Scope: {
      bindings: components["schemas"]["Binding"][];
      /** @description Any JSON value. */
      config?: unknown;
      created_at: string;
      enabled: boolean;
      id: string;
      name: string;
      parent_id?: string;
      revision: string;
      routes: components["schemas"]["Route"][];
      secret_refs: {
        [key: string]: string;
      };
      updated_at: string;
    };
    ScopeList: {
      items: components["schemas"]["Scope"][];
      next_cursor: string;
    };
    Secret: {
      failure?: string;
      /** @description The extension that keeps it itself, as part of a sign-in (GET /v1/sign-ins). */
      kept_by?: string;
      name: string;
      reference: string;
      referenced_by: string[];
      removable: boolean;
      resolves: boolean;
      store: string;
      used_by: components["schemas"]["SecretUse"][];
    };
    SecretUse: {
      id?: string;
      kind?: string;
      name?: string;
      pointer: string;
      secret?: string;
    };
    Secrets: {
      default_store: string;
      secrets: components["schemas"]["Secret"][];
    };
    Section: {
      actions?: components["schemas"]["Action"][];
      fields?: components["schemas"]["Field"][];
      links?: components["schemas"]["Link"][];
      messages?: components["schemas"]["Message"][];
      table?: components["schemas"]["Table"];
      text?: string;
      title?: string;
    };
    Segment: {
      artifacts?: components["schemas"]["Artifact"][];
      artifacts_pending?: boolean;
      container?: components["schemas"]["Container"];
      ended_at?: string;
      launch?: components["schemas"]["LaunchPhase"][];
      output_error?: string;
      parked?: boolean;
      recovered?: boolean;
      relaunched?: boolean;
      sandbox?: components["schemas"]["Sandbox"];
      started_at: string;
      wake_event_id?: string;
    };
    Setting: {
      name: string;
      set?: boolean;
      /** @description Any JSON value. */
      value?: unknown;
    };
    SignIn: {
      kind: string;
      /** @description The stored secret it is kept under. */
      name: string;
      /** @description Why an ended one ended. */
      reason?: string;
      /** @description What a config's secret_refs reads it with. */
      reference: string;
      /** @description What it is a sign-in to, such as a server's URL. */
      service: string;
      /** Format: date-time */
      signed_in_at?: string;
      /** @description Who signed in, as KIND:ID. */
      signed_in_by?: string;
      /** @description pending (started, never completed), signed_in or ended (somebody has to sign in again). */
      state: string;
      used_by: components["schemas"]["SecretUse"][];
    };
    SignInPage: {
      /**
       * Format: date-time
       * @description When it has to be started again.
       */
      expires_at: string;
      name: string;
      /** @description What the state parameter holds when the browser comes back. Complete the sign-in only for whoever started the one with this state. */
      state: string;
      /** @description The page to send the person's browser to. */
      url: string;
    };
    SignInRequest: {
      /** @description The kind's arguments, by name. */
      args?: {
        [key: string]: string;
      };
      /** @description The kind of sign-in: its extension's name, a dot and its own, such as mcp.server. */
      kind: string;
      /** @description Where the service sends the browser back to: https, or http to a loopback address, with no query. */
      redirect_uri: string;
      /** @description Secrets the arguments name: a name to a reference such as stored:crm_client. Never a value. */
      secrets?: {
        [key: string]: string;
      };
    };
    SignInReturnInput: {
      /** @description The query string the browser came back with, as it was. */
      query: string;
    };
    SignIns: {
      sign_ins: components["schemas"]["SignIn"][];
    };
    StoredSecret: {
      fell_back: boolean;
      name: string;
      reference: string;
      store: string;
    };
    Table: {
      columns: string[];
      rows: string[][];
    };
    TraceRouteRequest: {
      correlation_key?: components["schemas"]["KeyIn"];
      data?: components["schemas"]["PayloadIn"];
      source?: string;
      type: string;
      work_id?: string;
    };
    Trigger: {
      causation_id?: string;
      id: string;
      occurred_at?: string;
      source: string;
      type: string;
    };
    UnheardWork: {
      scope_id: string;
      /** @description The namespace of the source whose news stops. */
      source: string;
      work_id: string;
    };
    Usage: {
      attribution?: {
        [key: string]: string;
      };
      /** Format: int64 */
      cached_tokens?: number;
      cost?: number;
      currency?: string;
      /** Format: int64 */
      input_tokens?: number;
      /** Format: int64 */
      output_tokens?: number;
      units?: {
        [key: string]: number;
      };
    };
    UsageBudget: {
      binding?: string;
      counts: components["schemas"]["UsageBudgetCount"][];
      counts_left_out?: number;
      include_children?: boolean;
      max: number;
      per: string;
      period?: string;
      person?: string;
      resets_at?: string;
      scope_id?: string;
      unit: string;
      warn_at?: number;
      withheld?: boolean;
    };
    UsageBudgetCount: {
      display?: components["schemas"]["Display"];
      name?: string;
      person?: string;
      scope_id?: string;
      uncounted?: number;
      used: number;
      work_id?: string;
    };
    UsageDay: {
      amounts: {
        [key: string]: number;
      };
      attribution?: {
        [key: string]: string;
      };
      binding?: string;
      day: string;
      executor?: string;
      scope_id: string;
      turns: number;
    };
    UsageReport: {
      behind?: boolean;
      budgets: components["schemas"]["UsageBudget"][];
      days: components["schemas"]["UsageDay"][];
      from: string;
      runs?: components["schemas"]["UsageRun"][];
      to: string;
      work?: components["schemas"]["UsageWork"][];
    };
    UsageRun: {
      attempt?: number;
      erased?: components["schemas"]["Erased"];
      kind?: string;
      ref?: string;
      run_id: string;
      scope_id: string;
      state?: string;
      title?: string;
      uses: components["schemas"]["UsageUse"][];
      work_id: string;
    };
    UsageUse: {
      amounts: {
        [key: string]: number;
      };
      attribution?: {
        [key: string]: string;
      };
      binding?: string;
      executor?: string;
      turns: number;
    };
    UsageWork: {
      erased?: components["schemas"]["Erased"];
      kind?: string;
      ref?: string;
      runs: number;
      scope_id: string;
      state?: string;
      title?: string;
      uses: components["schemas"]["UsageUse"][];
      work_id: string;
    };
    ValidateConfigRequest: {
      /** @description Any JSON value. */
      config: unknown;
    };
    ValidateIncludeRequest: {
      /** @description Any JSON value. */
      fragment?: unknown;
      fragment_text?: string;
    } & (
      | {
          /** @description Any JSON value. */
          fragment: unknown;
        }
      | {
          fragment_text: string;
        }
    );
    ValidatedConfig: {
      candidate_hash: string;
      /** @description Any JSON value. */
      config: unknown;
      /** @description The unfinished Work that applying the config ends, because it moves the entry each came from to another scope. Only Work in scopes the caller may read. */
      ends_work?: components["schemas"]["EndedWork"][];
      /** @description The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the config moves the entry that reads it to another scope. Each is told. Only Work in scopes the caller may read. */
      unheard_work?: components["schemas"]["UnheardWork"][];
      valid: boolean;
    };
    ValidatedInclude: {
      /** @description The unfinished Work that applying the fragment ends, because it moves the entry each came from to another scope. Only Work in scopes the caller may read. */
      ends_work?: components["schemas"]["EndedWork"][];
      /** @description The unfinished Work that goes on but no longer hears about something it follows, such as a pull request its agent opened, because applying the fragment moves the entry that reads it to another scope. Each is told. Only Work in scopes the caller may read. */
      unheard_work?: components["schemas"]["UnheardWork"][];
      valid: boolean;
    };
    Wait: {
      after_sequence: string;
      created_at?: string;
      description?: string;
      due_at?: string;
      erased?: components["schemas"]["Erased"];
      execution_id: string;
      id: string;
      match: components["schemas"]["Match"];
      progress?: string;
      revision: string;
      state: string;
      timeout_timer_id?: string;
      updated_at?: string;
      wake_event_id?: string;
      work_id: string;
    };
    WaitList: {
      items: components["schemas"]["Wait"][];
      next_cursor: string;
    };
    Wake: {
      event: components["schemas"]["Event"];
      matched: boolean;
    };
    WakeWorkRequest: {
      correlation_key: components["schemas"]["KeyIn"];
      data?: components["schemas"]["PayloadIn"];
      delivery_id: string;
      expected_revision?: string;
      type: string;
    };
    Work: {
      context?: components["schemas"]["Payload"];
      correlation_keys: components["schemas"]["Key"][];
      created_at: string;
      display?: components["schemas"]["Display"];
      erased?: components["schemas"]["Erased"];
      id: string;
      kind: string;
      parent_id?: string;
      revision: string;
      scope_id: string;
      state: string;
      updated_at: string;
    };
    WorkControl: {
      event_id: string;
      work_id: string;
    };
    WorkDetail: {
      annotations?: components["schemas"]["Annotation"][];
      context?: components["schemas"]["Payload"];
      correlation_keys: components["schemas"]["Key"][];
      created_at: string;
      display?: components["schemas"]["Display"];
      erased?: components["schemas"]["Erased"];
      erasure?: components["schemas"]["Erasure"];
      hold?: components["schemas"]["Hold"];
      id: string;
      inputs: number;
      kind: string;
      parent_id?: string;
      revision: string;
      scope_id: string;
      state: string;
      updated_at: string;
    };
    WorkFacets: {
      executors: string[];
      scope_ids: string[];
      sources: string[];
      total: number;
    };
    WorkList: {
      items: components["schemas"]["WorkWith"][];
      next_cursor: string;
      total: number;
    };
    WorkWith: {
      actions?: components["schemas"]["Action"][];
      context?: components["schemas"]["Payload"];
      correlation_keys: components["schemas"]["Key"][];
      created_at: string;
      display?: components["schemas"]["Display"];
      erased?: components["schemas"]["Erased"];
      id: string;
      kind: string;
      panels?: components["schemas"]["Panel"][];
      parent_id?: string;
      revision: string;
      runs?: components["schemas"]["Run"][];
      scope_id: string;
      state: string;
      updated_at: string;
    };
    Workspace: {
      dir?: string;
      kind?: string;
      ref: string;
      summary?: string;
    };
  };
  responses: {
    /** @description A failure is `{"error": {"code", "message", "request_id", "details"?}}` with an HTTP status to match: `400 malformed`, `invalid_filter`, `query_not_allowed`, `idempotency_key_required` or `invalid_idempotency_key`, `401 unauthenticated` or `subject_unauthenticated`, `403 forbidden_role`, `forbidden_scope`, `forbidden_subject`, `subject_not_permitted` or `wrong_credential_class`, `404 not_found`, `405 method_not_allowed`, `409 revision_conflict`, `state_conflict` or `idempotency_conflict`, `410 cursor_expired`, `413 body_too_large`, `422 invalid_request` or `invalid_config` (with `details`: each diagnostic's `path`, `code` and `message`), `429 too_many_auth_failures` and `503 unavailable` (retry) or `503 starting` (the daemon holds its state but doesn't serve yet; the message says what it is doing). A route may answer with codes of its own; the HTTP API reference names them. */
    Error: {
      headers: {
        [name: string]: unknown;
      };
      content: {
        "application/json": components["schemas"]["Error"];
      };
    };
  };
  parameters: {
    /** @description The previous page's `next_cursor`, with the same filters. */
    Cursor: string;
    /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
    IdempotencyKeyOptional: string;
    /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
    IdempotencyKeyRequired: string;
    /** @description Items per page: 1 to 200 (50 by default). */
    Limit: number;
    /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
    Subject: string;
    /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
    SubjectToken: string;
  };
  requestBodies: never;
  headers: never;
  pathItems: never;
}
export type $defs = Record<string, never>;
export interface operations {
  listAddresses: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Addresses"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  revealAddress: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["RevealAddressRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Address"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listArtifacts: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        work_id?: string;
        execution_id?: string;
        kind?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ArtifactList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  artifactContent: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description The artifact's bytes. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/octet-stream": string;
        };
      };
      /** @description The one byte range a `Range` header asks for. */
      206: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/octet-stream": string;
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  audit: {
    parameters: {
      query?: {
        /** @description The sequence to read after (0, the default, reads from the start). */
        after?: string;
        /** @description 1 to 1000 records (1000 by default). */
        limit?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["AuditPage"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listIssuersRoute: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Issuers"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  putIssuer: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["PutIssuerRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Issuer"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  deleteIssuer: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RemovedIssuer"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listOperators: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Operators"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  addOperator: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["AddOperatorRequest"];
      };
    };
    responses: {
      /** @description Created: what the request made, in its envelope. */
      201: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["IssuedOperator"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  revoke: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["RevokeRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Revoked"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  rotate: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["RotateRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Rotated"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  requestBackup: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Backup"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getBackup: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Backup"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  capacity: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Capacity"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  config: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Config"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  applyConfig: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ApplyConfigRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["AppliedConfig"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  exportConfig: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ExportedConfig"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getInclude: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Include"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  applyInclude: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ApplyIncludeRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["AppliedConfig"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  validateInclude: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ValidateIncludeRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ValidatedInclude"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  validateConfig: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ValidateConfigRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ValidatedConfig"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  doctor: {
    parameters: {
      query?: {
        /** @description `true` resolves every secret reference the config makes, and needs admin. */
        check_secrets?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Doctor"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  drainStatus: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["DrainStatus"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  drainBegin: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["DrainBeginRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["DrainStatus"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  drainEnd: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["DrainStatus"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listEvents: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        work_id?: string;
        /** @description The external ID of a correlation key, whatever its source. It also finds the keys beneath it: `issue/12` finds `issue/12/generation/2`, and not `issue/120`. */
        key?: string;
        type?: string;
        after_sequence?: string;
        /** @description The order of the list; a leading `-` puts the latest first. */
        sort?: string;
        /** @description Adds to each item what its own endpoint returns, comma-separated. On events, `description` adds what the event says to a person reading its Work's history. */
        with?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["EventWithList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  postEvent: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["PostEventRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Event"];
          };
        };
      };
      /** @description Created: what the request made, in its envelope. */
      201: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Event"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getEvent: {
    parameters: {
      query?: {
        /** @description `route` adds the Event's routing explanation, as `GET /v1/events/{id}/route` gives it. */
        with?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["EventWith"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  rerouteEvent: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ReasonRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["EventControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  eventRoute: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["EventRoute"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  skipEvent: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ReasonRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["EventControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listExecutions: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        work_id?: string;
        /** @description A state, or several comma-separated where the list allows. */
        state?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ExecutionList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getExecution: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Execution"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  cancelExecution: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ExecutionControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listExtensions: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Extensions"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  health: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Health"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listPages: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Pages"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  planUsage: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["PlanUsage"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  portability: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Portability"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  runProbe: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The probe's full name: its extension's, a dot and its own, such as mcp.server. */
        probe: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ProbeRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ProbeResult"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  quiescence: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Quiescence"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  stopIfQuiescent: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["QuiescenceStop"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  installRelease: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["InstallReleaseRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["InstalledRelease"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listRuns: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        work_id?: string;
        /** @description A state, or several comma-separated where the list allows. */
        state?: string;
        executor_binding?: string;
        executor?: string;
        work_kind?: string;
        outcome?: string;
        /** @description The order of the list; a leading `-` puts the latest first. */
        sort?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RunList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getRun: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Run"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  liveRun: {
    parameters: {
      query?: {
        /** @description The most bytes of each output to return, from the end: a positive byte count up to 4 MiB (64 KiB by default). */
        tail?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["LiveRun"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  schema: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Schema"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listScopes: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        parent_id?: string;
        /** @description `true` or `false`. */
        enabled?: string;
        /** @description Keeps only the scopes the caller holds this role in: `view`, `operate`, `configure` or `admin`. */
        may?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ScopeList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getScope: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Scope"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listScopeActions: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Actions"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  invokeScopeAction: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The action provider: an extension's name. */
        provider: string;
        /** @description The action's ID. */
        action: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ActionRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Acted"];
          };
        };
      };
      /** @description Created: what the request made, in its envelope. */
      201: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Acted"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listChoices: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The extension entry's type, as the scope's config has it. */
        type: string;
        /** @description The extension entry's name in the scope. */
        name: string;
        /** @description The field at the top level of the entry's config. */
        field: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Choices"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listScopePanels: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Panels"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  reconcileScope: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ReconcileScopeRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Reconcile"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  routeSamples: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RouteSamples"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  traceRoute: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["TraceRouteRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RouteTrace"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listSecrets: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Secrets"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  putSecret: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["PutSecretRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["StoredSecret"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  deleteSecret: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RemovedSecret"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  refreshSecret: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["RefreshedSecret"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listSignIns: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["SignIns"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  startSignIn: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["SignInRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["SignInPage"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  forgetSignIn: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ForgottenSignIn"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  completeSignIn: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["SignInReturnInput"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["SignIn"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  usage: {
    parameters: {
      query?: {
        /** @description The first UTC day, `YYYY-MM-DD` (29 days before `to` by default). At most a year before `to`. */
        from?: string;
        /** @description The last UTC day, `YYYY-MM-DD` (today by default). */
        to?: string;
        /** @description How many of the Work, and of the runs, that cost the most in that time to list too, the dearest first (1 to 100; none by default). */
        top?: string;
        /** @description Gives only the budgets one person has, each with what they have used, and no days: `kind:id`, such as `github:octocat`. It goes with no other parameter. */
        person?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["UsageReport"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listWaits: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        work_id?: string;
        execution_id?: string;
        /** @description A state, or several comma-separated where the list allows. */
        state?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WaitList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getWait: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Wait"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listWork: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        /** @description A state, or several comma-separated where the list allows. */
        state?: string;
        kind?: string;
        parent_id?: string;
        /** @description The external ID of a correlation key, whatever its source. It also finds the keys beneath it: `issue/12` finds `issue/12/generation/2`, and not `issue/120`. */
        key?: string;
        source?: string;
        executor?: string;
        updated_after?: string;
        /** @description Words that must all appear in each Work's title, reference, kind, ID, scope (its ID or name), state, keys, requester, links or latest outcome. */
        q?: string;
        /** @description The order of the list; a leading `-` puts the latest first. */
        sort?: string;
        /** @description Adds to each item what its own endpoint returns, comma-separated. On events, `description` adds what the event says to a person reading its Work's history. */
        with?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkList"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  postWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["PostWorkRequest"];
      };
    };
    responses: {
      /** @description Created: what the request made, in its envelope. */
      201: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["CreatedWork"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  workFacets: {
    parameters: {
      query?: {
        /** @description Items per page: 1 to 200 (50 by default). */
        limit?: components["parameters"]["Limit"];
        /** @description The previous page's `next_cursor`, with the same filters. */
        cursor?: components["parameters"]["Cursor"];
        scope_id?: string;
        /** @description A state, or several comma-separated where the list allows. */
        state?: string;
        kind?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path?: never;
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkFacets"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  getWork: {
    parameters: {
      query?: {
        /** @description `runtime` leaves out the extensions' annotations, keeping the host's own. */
        annotations?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkDetail"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listWorkActions: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Actions"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  invokeWorkAction: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
        /** @description The action provider: an extension's name. */
        provider: string;
        /** @description The action's ID. */
        action: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ActionRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Acted"];
          };
        };
      };
      /** @description Created: what the request made, in its envelope. */
      201: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Acted"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  attachWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["AttachCommand"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  cancelWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  clearContinuity: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  configCandidate: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ConfigCandidate"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  containerAttach: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["NoBody"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ContainerAttachment"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  containerDetach: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ContainerDetachRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Detached"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  workContinuity: {
    parameters: {
      query?: {
        /** @description The most bytes of each output to return, from the end: a positive byte count up to 4 MiB (64 KiB by default). */
        tail?: string;
      };
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Continuity"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  eraseWork: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. */
        "Idempotency-Key"?: components["parameters"]["IdempotencyKeyOptional"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["EraseWorkRequest"];
      };
    };
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ErasedWork"];
          };
        };
      };
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ErasedWork"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  workFlow: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Flow"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  holdWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  interruptWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["ExecutionControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  listWorkPanels: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description Success: the data in its envelope. */
      200: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Panels"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  rebindWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["RebindWorkRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Rebound"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  releaseWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Release"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  retryWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["ControlRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["WorkControl"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  openTerminal: {
    parameters: {
      query?: never;
      header?: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody?: never;
    responses: {
      /** @description A WebSocket to the Work's terminal. */
      101: {
        headers: {
          [name: string]: unknown;
        };
        content?: never;
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
  wakeWork: {
    parameters: {
      query?: never;
      header: {
        /** @description `KIND:ID`: the person this request is for, from a credential with `act_for` that kind (or `operator`). The host checks the credential may act for them and records them as the actor. */
        "Open-Conduit-Subject"?: components["parameters"]["Subject"];
        /** @description The signed-in operator's own credential, from a client trusted to act for operators, in place of naming them in `Open-Conduit-Subject`. */
        "Open-Conduit-Subject-Token"?: components["parameters"]["SubjectToken"];
        /** @description Makes the request safe to retry: the same key with the same body, within 30 days, returns the first response. 1 to 128 printable ASCII characters. Required: a request without one is `400 idempotency_key_required`. */
        "Idempotency-Key": components["parameters"]["IdempotencyKeyRequired"];
      };
      path: {
        /** @description The record's ID, percent-encoded as one path segment. */
        id: string;
      };
      cookie?: never;
    };
    requestBody: {
      content: {
        "application/json": components["schemas"]["WakeWorkRequest"];
      };
    };
    responses: {
      /** @description Accepted: the request is recorded and the runtime acts on it. The data is in its envelope. */
      202: {
        headers: {
          [name: string]: unknown;
        };
        content: {
          "application/json": {
            data: components["schemas"]["Wake"];
          };
        };
      };
      "4XX": components["responses"]["Error"];
      "5XX": components["responses"]["Error"];
    };
  };
}
