---
title: Share it with a team
description: Run one daemon on a server for a team, with backups, a credential and role for each person, and the web view behind your own sign-in.
---

One daemon can serve a team. It runs on a server under an account of its own, and each person reaches it under their own name. This guide puts together pieces the other guides cover one at a time:

- [the background service](../background-service/) keeps the daemon running
- [scheduled backups](../backups/) keep its state
- [named operators](../operating/#more-than-one-operator) give each person a credential and a role
- [remote runners](../remote-runners/) move the runs to other machines, if you want them there

To run it on Kubernetes, ECS or Nomad instead of a login account, start from the image and [run it on a cluster](../headless/). To have a standby on a second server take over when the first goes, keep the state in [PostgreSQL](../postgres/).

## 1. An account on the server

This walks through a Linux server, `conduit.example.com`, with an account `conduit` that owns the daemon, its state and its logins. Everyone else reaches the daemon through that account in the narrow ways below, never with a shell.

```sh
sudo useradd --create-home --shell /bin/bash conduit
sudo loginctl enable-linger conduit    # its user services run without anyone logged in
sudo machinectl shell conduit@         # a login shell with its user bus, for systemctl --user
```

As `conduit`, [install Open Conduit](/open-conduit/start/install/), sign `gh` and `claude` in, and [set it up](/open-conduit/start/quick-start/) as you would on your own machine. There is no desktop session to unlock a keyring, so store secrets with `file:` or `cmd:` references (see [configuration](../configuration/)).

Then install the service with the web view on:

```sh
open-conduit service install --web --web-host conduit.example.com
```

The daemon's state, its management socket and its operator token stay owner-only under `~conduit/.local/state/open-conduit`. Whoever can log in as `conduit` holds the owner's token and is `operator:local`, so keep that to the people who administer the server.

## 2. Backups off the machine

The daemon backs itself up every day, without stopping, into `backups/` in its state directory and keeps the newest seven (see [scheduled backups](/open-conduit/architecture/recovery/#scheduled-backups)). That survives a bad release, not a lost disk. Ship them to a [backup destination](/open-conduit/guides/backups/#ship-bundles-off-this-machine) such as an S3 bucket, copy each bundle elsewhere with whatever the server already uses (a `restic` or `rsync` timer, a volume snapshot), or point the bundles at a mounted volume:

```sh
open-conduit service install --web --web-host conduit.example.com --backup-dir /mnt/backups/open-conduit
```

The backup directory may be a network mount, unlike the state directory. A bundle is written by one process, but it is still a SQLite file plus renames and directory syncs, so doctor warns about a network mount. Run `open-conduit backup verify` on a bundle there before relying on it.

A bundle holds the database and the artifacts runs kept, and the database holds every config generation, so a restored daemon runs the config it had and `open-conduit config export` writes the file back. It does not hold secret values, installed packages or the agents' logins: keep the secrets and the list of packages with the server's own setup, and expect to sign `gh` and `claude` in again on a new server. [Restore](../backups/#restore) is the same as on one machine.

## 3. A credential and a role for each person

Issue each person a credential with the role they need (see the [roles table](../operating/#more-than-one-operator)):

```sh
open-conduit auth add alice --role operate --out alice.token
```

Give alice the file over a channel you trust; it is the only copy. Add `--ttl 720h` (or any duration) to make it expire, so access lapses unless you issue another. Everything she does is recorded as `operator:alice`, and anything her role doesn't allow is refused with `forbidden_role`. To let her answer an agent's questions and approvals too, add `operator:alice` to the `human` entry's `responders`.

### A role in one team's scopes only

When several teams share the daemon, give each person a role where they work rather than everywhere. A grant is a role at a scope, and it covers that scope and every scope beneath it:

```sh
open-conduit auth add bea --grants support=operate,billing=view --out bea.token
```

bea can run controls on Work in `support` and its child scopes, and read `billing` and its children. Everything else is closed to her. Lists show her only the Work, Events and runs in those scopes, whatever filter she gives, and a read or control aimed at anything else is refused with `forbidden_scope`. A grant is `view` or `operate`. `admin` is only ever daemon-wide, because config, secrets and operators belong to the whole daemon. For the same reason, `config`, `doctor` and the extensions' pages need a daemon-wide role. `--role view --grants support=operate` combines the two: she can read everything and operate only in `support`. To change someone's grants, revoke the credential and issue another.

### Reach the daemon over TLS

To give alice, or a service of yours, an HTTPS endpoint (behind your load balancer, say), turn on the management listener with a certificate and key:

```sh
open-conduit serve --management-addr 0.0.0.0:8443 \
  --management-tls-cert /etc/open-conduit/tls.crt --management-tls-key /etc/open-conduit/tls.key \
  --management-client-ca /etc/open-conduit/clients-ca.pem
```

`--management-client-ca` is optional: with it, every connection must also present a client certificate that CA signed, which is worth having on any address outside a private network. A renewed certificate is picked up without a restart. If a proxy on the same machine terminates TLS, serve plaintext to it on loopback instead: `--management-addr 127.0.0.1:8443 --management-trusted-proxy`. Anything else that would serve plaintext, or a listener missing part of its setup, stops `serve` from starting. Give the paths as absolute paths when you install the service.

alice then points the CLI at it, with her credential, the CA her copy should trust, and her client certificate if you asked for one:

```sh
export OPEN_CONDUIT_ENDPOINT=https://conduit.example.com:8443
export OPEN_CONDUIT_TOKEN_FILE="$HOME/alice.token"    # mode 0600
export OPEN_CONDUIT_CA_FILE="$HOME/conduit-ca.pem"   # trust only this CA; leave unset for a public certificate
export OPEN_CONDUIT_CLIENT_CERT="$HOME/alice.crt" OPEN_CONDUIT_CLIENT_KEY="$HOME/alice.key"
open-conduit work list
```

A CI job, which gets its secrets as environment variables, can set `OPEN_CONDUIT_TOKEN` to the token (or to a token file's contents) instead of writing it to a file first. It comes after `--token-file` and ahead of `OPEN_CONDUIT_TOKEN_FILE`, there is no flag for it, so it never shows in the process list, and the CLI never prints it. Give the job an operator of its own (`auth add ci --out ci.token`, then store the file's contents as the secret), so its calls are recorded under its name and it can be revoked alone. `auth rotate` refuses a token from the environment, since there is no file to write the replacement to.

To keep that beside her own local daemon rather than in her shell, she can name it as a profile in `~/.config/open-conduit/cli.json` (`open-conduit profile path` prints where):

```json
{
  "profiles": {
    "team": {
      "endpoint": "https://conduit.example.com:8443",
      "token_file": "~/alice.token",
      "ca_file": "~/conduit-ca.pem",
      "client_cert": "~/alice.crt",
      "client_key": "~/alice.key"
    }
  }
}
```

`open-conduit --profile team work list` uses it for one command, `OPEN_CONDUIT_PROFILE=team` for a shell, and `open-conduit profile use team` for every command until `profile use --none` goes back to the local daemon. In CI, `"token_env": "CONDUIT_TOKEN"` in place of `token_file` reads the token from that variable; the file names where a token is, never the token. `open-conduit profile list` and `profile show` say which profile is in use and why. Flags and environment variables still win, and an endpoint given either way sets the profile aside.

Every call still needs her credential, and her role and grants decide what it may do, exactly as on the socket. Once a client has failed to authenticate 10 times in a minute, its further failures are refused for the rest of that minute and logged; a good credential from the same address is still served. `work attach` and `container attach` run on the daemon's machine, so over the network they say what to run there instead.

### Or relay the socket over SSH

Without the listener, the management API is served only on a Unix socket, so alice reaches it over SSH. Her key goes in `~conduit/.ssh/authorized_keys` with a forced command that connects to the socket and does nothing else:

```
restrict,command="socat - UNIX-CONNECT:/home/conduit/.local/state/open-conduit/management.sock" ssh-ed25519 AAAA… alice
```

`restrict` turns off shells, port forwarding and agent forwarding, and the command ignores whatever alice asks to run, so the key opens a stream to the management socket and nothing else. What she may do there is decided by her credential and its role. The server needs `socat` installed.

On her own machine, alice relays a local socket to the server and points the CLI at it and at her credential:

```sh
socat UNIX-LISTEN:"$HOME/.open-conduit.sock",fork,umask=077 EXEC:'ssh -T conduit@conduit.example.com' &
export OPEN_CONDUIT_SOCKET="$HOME/.open-conduit.sock"
export OPEN_CONDUIT_TOKEN_FILE="$HOME/alice.token"    # mode 0600
open-conduit work list
open-conduit tui
```

Each connection the CLI makes opens one SSH session. Over this relay, add `--stream` to `work attach` or `container attach`: the daemon runs the session beside the run and relays its terminal to you. Over an `https://` endpoint they do this by themselves. It needs the `operate` role. The web view's **Attach to session** opens the same terminal in the browser.

To take someone's access away, revoke their credentials (`auth revoke`, with each ID from `auth operators`) and remove their key. A credential with a TTL also lapses on its own at its expiry.

### Or let your identity provider decide

A company that runs joiners, movers and leavers through an identity provider (Okta, Entra ID, Google, Keycloak, anything that speaks OpenID Connect) can let it be the source of who may reach the daemon. Open Conduit doesn't run a sign-in flow or keep passwords: people get a token from the identity provider the way they already do, and the daemon checks it on every call. Trust the issuer once, with the groups that may do something:

```sh
open-conduit auth issuer set corp --type oidc \
  --config '{"issuer": "https://login.example.com/", "audience": "open-conduit"}' \
  --groups '{"platform-admins": "admin", "engineering": "operate", "everyone": "view"}'
```

The `oidc` package, bundled with the release, checks each token's signature against the keys the issuer publishes, and that it was issued by that issuer, for that audience, and hasn't expired. `open-conduit adapters oidc` lists its other settings: `jwks_url`, inline `keys`, which claims carry the person (`subject_claim`, default `sub`) and their groups (`groups_claim`, default `groups`), and the clock `leeway`.

Someone in `engineering` then calls with their token in place of a credential file. `OPEN_CONDUIT_TOKEN_FILE` may point at a private (0600) file holding just the token. Everything they do is recorded as `operator:corp:<subject>`. Work pages call them by the `name` in their latest token, or its `email`, or the subject when it has neither; `auth issuer remove` forgets those names. Their role is the highest one their groups map to. Someone whose groups map to none gets in but may do nothing. Leaving the company, or leaving the group, takes effect when their token expires, and removing a group from the table takes effect on the next call. The daemon checks the token on its first use and then until it expires, without asking the identity provider again, and it keeps working through a short outage of the identity provider. Your own credential never depends on the issuer, so you can still get in when the identity provider is down.

To give a group a role in some scopes only, add `--grants` rows to the issuer. Members of `support-oncall` then operate in `support` and its child scopes and nowhere else, as in the section above:

```sh
open-conduit auth issuer set corp --type oidc --config '…'   --groups '{"platform-admins": "admin"}'   --grants '[{"group": "support-oncall", "scope": "support", "role": "operate"}]'
```

Only an admin can list or trust issuers or change their groups (`auth issuers` lists them, `auth issuer remove corp` stops trusting it), and each change is recorded in the daemon's log. The table lives in the daemon's own store, not in the config file, so applying a config can't grant anyone a role. To let someone answer an agent's questions, add `operator:corp:<subject>` to the `human` entry's `responders`.

## 4. The web view behind your own sign-in

The web view only listens on loopback, so it is never reachable from another machine on its own. To reach it from a browser, put a reverse proxy on the same server that serves HTTPS, signs people in (with your identity provider, GitHub or Google through [oauth2-proxy](https://oauth2-proxy.github.io/oauth2-proxy/), say, or your tailnet) and forwards to `127.0.0.1:7420`.

The proxy must pass the browser's `Host` header through unchanged, so that the view sees the name it was started with (`--web-host`). It refuses any other name, and refuses a change whose `Origin` doesn't match. Caddy does this by default:

```
conduit.example.com {
	header Strict-Transport-Security "max-age=31536000"
	# your sign-in goes here, e.g. forward_auth to oauth2-proxy
	reverse_proxy 127.0.0.1:7420
}
```

With nginx, add `proxy_set_header Host $host;` and the same `Strict-Transport-Security` header.

The view marks its cookies `Secure` when a request arrives by its bare name, as it does through the proxy, so a signed-in browser never sends its session over plain HTTP. The HSTS header makes the browser use HTTPS for the name from the start, so a typed `http://` address never leaves the machine either.

Once signed in to the proxy, a person opens the view's own sign-in URL once to start a session (unless the proxy passes each person's credential, [below](#or-let-each-person-act-as-themselves), when it needs nothing more). `open-conduit web url --host conduit.example.com` prints its token; use it as `https://conduit.example.com/login?token=…`.

**By default, everyone who uses the web view acts as you.** The view holds the owner's token, so whatever anyone does there is recorded as `operator:local`, with the `admin` role. The proxy decides who gets in, but not what they may do once inside. Give such a view only to people you would trust with the server.

### Or let each person act as themselves

When your proxy signs people in with an identity provider the daemon trusts (see [step 3](#or-let-your-identity-provider-decide)), it can pass each person's own token to the view, and the view then acts for that person on every call. Everything they do is recorded as them (`operator:corp:<subject>`), through the view, and they may do only what their groups allow, and nothing the view's own credential doesn't. The view holds a credential of its own that may act for operators, not yours:

```sh
open-conduit auth add web-console --role admin --act-for operator --out ~/.config/open-conduit/web-console.token
open-conduit service install --web --web-host conduit.example.com \
  --web-subject-header X-Forwarded-Access-Token \
  --web-token-file ~/.config/open-conduit/web-console.token
```

With oauth2-proxy, `--pass-access-token` sends the token in `X-Forwarded-Access-Token`; if your provider's access token isn't a JWT the `oidc` package can check, use `--pass-authorization-header` and `--web-subject-header Authorization` to send the ID token instead. Once the header is set, the view refuses any request that comes without it, rather than acting as itself, and the daemon refuses a token it can't verify. It reads nothing it caches for one person on behalf of another, and each browser's form token and list of recent changes are its own.

The proxy is then the sign-in, and needs nothing but the header: there is no sign-in URL to open or token to hand out, and signing out is the proxy's. A change still needs the form token of a page that browser loaded, which the view binds to a random value it keeps in a cookie of its own (`__Host-oc_browser` through HTTPS), so another site can't make one in a signed-in person's name. The view's role (`admin` above) is the most anyone can do through it: someone in `platform-admins` through a view issued `--role operate` can't apply config.

A named operator can be acted for too: a frontend of your own, with a credential issued `--act-for operator`, sends `Open-Conduit-Subject: operator:alice` and acts with alice's role and grants. A frontend can also act for people of its own kind, who have no role: issued `--act-for acme-ui`, it sends `Open-Conduit-Subject: acme-ui:alice`, and alice may answer and approve (actions) but nothing else, so a `human` entry's `responders` can name `acme-ui:alice`. The [HTTP API reference](../../reference/http-api/#acting-for-someone) has the detail.

### Name it and link back to your portal

When people reach the view from a portal of your own, tell it so: `--web-name "Acme agents"` names the deployment beside the Open Conduit wordmark and in each page's title, and `--web-portal-url https://portal.acme.example --web-portal-label "Acme portal"` puts a link back to the portal in the header (`open-conduit web` takes them as `--name`, `--portal-url` and `--portal-label`). The URL is an `https://` URL or a path on the view's own name such as `/portal`; the label defaults to "Portal". This names the deployment; it doesn't restyle the view.

### Share the light or dark choice with your site

The view remembers whether a person chose light or dark for itself alone. When it sits beside your own site, say the view on `agents.acme.example` and your site on `portal.acme.example`, `--web-theme-domain acme.example` shares the choice between them (`open-conduit web` takes it as `--theme-domain`). The domain is the view's `--web-host` or one above it; anything else is refused at start.

The choice is then a cookie on that domain, `oc-theme=light` or `oc-theme=dark`. Your site reads it and writes it from its own page or server, with `Domain=acme.example; Path=/; SameSite=Lax`, `Secure` on HTTPS and a `Max-Age` so that it lasts. Each site shows the other's choice on its next page load. No cookie means follow the system: choosing **System** in the view removes it, and your site can do the same. The view ignores any other value. Every site under the domain can read and set the cookie. The view's page sets it from its own script, so a proxy that drops `Set-Cookie` headers from the view doesn't get in the way.

### When people have no shell on the server

Some pages suggest a command, such as `open-conduit config set` on Configuration. If the people who use the view can't run commands on the daemon's machine, add `--web-no-shell` (`open-conduit web --no-shell`) and those are left out. Configuration still links to the setup page when a setup package is installed. This changes what the view says, not what anyone may do. Text the daemon itself reports, such as the detail of a doctor check, can still name a command.

Mark the credentials you make for the server's own use with `auth add … --for-host`, such as `web-console` above. **Admin → Operators** then lists them under "The daemon's own", apart from the ones you gave people.

### Draw your own bar

If people use the view beside pages of your own, two bars for one product get in the way. `--web-bar-script /host/bar.js` (`--bar-script` for `open-conduit web`) lets your bar take the place of the view's. The value is a path on the view's own name that your proxy serves in front of the view. A URL on another origin is refused, and the view's Content-Security-Policy wouldn't run it.

The view loads the script with `defer` on every page and gives it an empty element to fill, `#host-bar`:

| On `#host-bar` | Says |
| --- | --- |
| `data-section` | The part of the view the page is in: `work`, `attention` (Needs you), `config`, `admin` (Secrets, Operators, Doctor, Status and Update) or `page` (an extension's page) |
| `data-page` | The extension page's ID when the section is `page`, otherwise empty |
| `data-needs-you` | How many Works need a person. It changes when a page that keeps itself up to date reads a new count, so watch it with a `MutationObserver`. |
| `data-pages` | The extension pages in the navigation, as JSON: `[{"id": "setup", "title": "Setup", "href": "/pages/setup"}]` |

The element is hidden, and the view's own bar shown, until the script sets `data-ready` on it. So if the script doesn't load, people keep the view's navigation. Set it once the bar is drawn:

```js
const bar = document.getElementById("host-bar");
const link = (href, text, on) => {
  const a = document.createElement("a");
  a.href = href;
  a.textContent = text;
  if (on) a.setAttribute("aria-current", "page");
  return a;
};
const draw = () => {
  const { section, page, needsYou, pages } = bar.dataset;
  bar.replaceChildren(
    link("/", "Work", section === "work"),
    link("/attention", `Needs you (${needsYou})`, section === "attention"),
    ...JSON.parse(pages).map((p) => link(p.href, p.title, p.id === page)),
    link("/config", "Advanced", section === "config" || section === "admin"),
  );
};
draw();
new MutationObserver(draw).observe(bar, { attributeFilter: ["data-needs-you"] });
bar.setAttribute("data-ready", "");
```

- **Pages to link to**: `/` (Work), `/attention`, `/config` and whatever `data-pages` lists.
- **Size**: the element is as tall as the view's own bar (`--bar-h`, 56px) and stays at the top, so nothing moves when they swap.
- **Styles and requests**: the policy allows only the view's own origin, and no inline `<style>` or `style` attributes. Load a stylesheet from a path your proxy serves.
- **Theme**: `data-theme` on `<html>` is `light` or `dark` once a person has chosen one, and absent while the view follows their system.
- **Buttons**: a button in your bar with `data-palette` opens Jump to Work, `data-help` the keyboard shortcuts, `data-theme-toggle` switches between light and dark, and `data-theme-set="system"` (or `light`, `dark`) chooses that one. Put them in the page itself, not in a shadow root. The keyboard shortcuts work without them.

With the option set, the view also folds its internals away, whether or not the script loads. There is no status bar. Configuration, Secrets, Operators, Doctor and a Status page are one group with its own tabs, so one link to `/config` reaches them all. Status shows what the status bar did: the daemon's state and version, the active generation, the slots in use, a newer release and **Sign out everywhere**, where those apply. Needs you is a tab of the Work page.

## 5. Runs on other machines

By default runs execute on the server, as `conduit`. To keep heavy builds or untrusted repositories off it, give a binding a [remote runner](../remote-runners/) or a [container](../sandboxes/#containers). The daemon stays on the server and still checks every toolbelt call.

## 6. Limits the config can't exceed

Anyone with the `admin` role can change any part of the config, including its settings and secret references. To set limits that hold even against them, give the daemon a policy: a JSON file the server's own administrator owns, named with `serve --policy FILE` (or `OPEN_CONDUIT_POLICY`) and read once at start. No management route writes it.

```jsonc
{"version": 1,
 "executors": ["claude-code", "shell"],
 "secret_schemes": ["env", "file"],
 "limits": {"concurrency": 8},
 "budgets": [{"unit": "usd", "per": "all", "period": "day", "max": 200}],
 "isolation": "required"}
```

A config that breaks a rule is refused with `policy_denied` when it is checked or applied, and a ceiling the config doesn't set runs at the ceiling. An absent list leaves that thing unrestricted; an empty one allows none of it. A `stored:` reference needs no entry of its own: it is allowed when the store it reads is (here the file, since the keyring isn't listed). Listing `stored` grants it the keyring and the file both. `doctor`'s `policy` check shows the file's path and digest and anything clamped. Keep the file out of the daemon account's reach, since code running as that account could rewrite a file it owns. [Daemon policy](/open-conduit/architecture/config-management/#daemon-policy) lists every field.
