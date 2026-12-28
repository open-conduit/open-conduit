---
title: Usage telemetry
description: What anonymous usage data the daemon sends, and how to turn it off.
---

A release build of the daemon sends a few anonymous events to the project's PostHog (EU cloud), so we can see how many installs there are, how much they run and which extensions they use. It's on by default and easy to turn off.

The daemon tells you so the first time it starts on a state directory, before it sends anything: what the reports hold, how to turn them off and where this page is. `open-conduit serve` says it in the terminal, and `open-conduit service install` says it for the background service. It is said once, and not at all when reports are off.

## Turn it off

Any one of these turns it off:

- `open-conduit serve --no-telemetry`, or `open-conduit service install --no-telemetry` for the background service (the flag goes into the service's command line, and `service install` adds it when either variable below is set in your shell);
- `OPEN_CONDUIT_NO_TELEMETRY=1` in the daemon's environment;
- `DO_NOT_TRACK=1` in the daemon's environment.

A build without a release version (`go install` from a checkout, `make build`) never sends anything.

`open-conduit dev` and `open-conduit try` never send anything either, so they show no notice. Each runs a throwaway daemon on a new state directory, which would otherwise count as another install every time.

## What is sent

| Event | When |
| --- | --- |
| `install` | the first time a daemon starts on a state directory |
| `daemon_started` | each time the daemon starts |
| `daemon_heartbeat` | once a day while it runs |
| `daemon_stopped` | when it stops |

An event has these fields and no others:

| Field | Sent with | What it holds |
| --- | --- | --- |
| `event`, `timestamp` | every event | which event it is, and when it was sent |
| `distinct_id` | every event | a random install ID, kept in `telemetry-id` in the state directory (delete the file to get a new one) |
| `version`, `commit` | every event | the Open Conduit version and commit |
| `os`, `arch` | every event | the operating system and architecture |
| `scopes`, `scopes_enabled` | `daemon_started`, `daemon_heartbeat`, `daemon_stopped` | how many scopes the active configuration has, and how many are enabled |
| `extensions`, `connections`, `executors` | `daemon_started`, `daemon_heartbeat`, `daemon_stopped` | the types of the first-party extensions, connections and executors the configuration uses, such as `github`, `slack` or `claude-code` |
| `third_party_types` | `daemon_started`, `daemon_heartbeat`, `daemon_stopped` | how many types come from installed third-party packages (a count, never their names) |
| `work_created` | `daemon_heartbeat`, `daemon_stopped` | how many Work items were created since the last report |
| `runs` | `daemon_heartbeat`, `daemon_stopped` | how many runs finished since the last report |
| `runs_completed`, `runs_failed`, `runs_waiting`, `runs_handoff`, `runs_cancelled` | `daemon_heartbeat`, `daemon_stopped` | how many of those runs finished in each state |
| `error` | `daemon_stopped` | whether the daemon stopped on an error: empty, or only its kind (`install_removed` or `other`), never its message |
| `api_key`, `$lib` | every event | the project's public PostHog key, and `open-conduit` as the sender's name |
| `$process_person_profile`, `$geoip_disable` | every event | tell PostHog to keep no person profile and to add no location from the sender's IP address |

## What is never sent

No names of scopes, bindings, connections or extension entries, no repositories, issues, paths, hostnames, prompts, outcomes, logs, error text or secrets. The events are anonymous: PostHog stores no person profile for them and adds no location from the sender's IP address, and the install ID isn't tied to a person or a machine. A report is an HTTPS request to `eu.i.posthog.com`, so PostHog's servers see the IP address it comes from, as any server does.

Telemetry never affects the daemon: a report that fails is dropped and not retried.
