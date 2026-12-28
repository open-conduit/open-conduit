---
title: Install
description: Install Open Conduit with Homebrew, a release binary, a container image or from source.
---

To have your own coding agent install and set it up for you, give it [Point your agent here](/open-conduit/start/agents/).

Open Conduit ships two commands, kept side by side:

- `open-conduit` is the daemon and operator client.
- `os` is the small toolbelt that shell commands call from inside a run. The daemon looks for it beside its own executable.

Homebrew, the release archives and the install script also carry the extension packages beside the binaries, in `extensions/`: the first-party integrations, executors and providers (GitHub, Slack, Linear, Jira, Claude Code, the [Codex executor](/open-conduit/guides/codex/), the [Antigravity executor](/open-conduit/guides/antigravity/), the [Chat Completions executor](/open-conduit/guides/chat-completions/), the [MCP bridge](/open-conduit/guides/mcp-servers/), the shell executor and the rest), and the setup assistant in `extensions/setup/`, which runs `init --with claude` (or `--with codex`) and the browser setup and gives a fresh install its first configuration. A build [from source](#from-source) installs them one by one.

A release build sends anonymous usage telemetry: a daily count of runs and the scopes and first-party extensions in use. [Usage telemetry](/open-conduit/reference/telemetry/) lists exactly what is sent; `open-conduit serve --no-telemetry` or `DO_NOT_TRACK=1` turns it off.

You also need the CLIs of the services you use: a coding agent for agent bindings, [Claude Code](https://docs.anthropic.com/en/docs/claude-code), the [Codex CLI](https://developers.openai.com/codex/cli) or Google's [Antigravity CLI](https://antigravity.google/docs/cli/headless/), installed and signed in, and optionally the GitHub CLI (`gh`), whose login is the default GitHub credential.

## Homebrew

```sh
brew install open-conduit/tap/open-conduit
```

The cask puts only `open-conduit` on your PATH. `os` stays beside it in the cask's own directory, where the daemon finds it, so it can't clash with another command of that name. A `brew upgrade` keeps the [background service](/open-conduit/guides/background-service/) and restarts it on the new version. Run `open-conduit service uninstall` before `brew uninstall`, or use `brew uninstall --zap`, which removes the service with the cask.

## Release binaries

Archives for macOS and Linux, on amd64 and arm64, are on the [releases page](https://github.com/open-conduit/open-conduit/releases) as `open-conduit_<version>_<os>_<arch>.tar.gz`, with a `checksums.txt` and its cosign signature, `checksums.txt.sigstore.json`. [SECURITY.md](https://github.com/open-conduit/open-conduit/blob/main/SECURITY.md#trust-model) shows how to verify both by hand. Each holds `open-conduit`, `os` and the bundled `extensions/` directory; keep them together.

The install script downloads the latest release, verifies its checksum (and, if `cosign` is installed, the signature on the checksums), puts both binaries and `extensions/` in `~/.local/lib/open-conduit` and links `open-conduit` into `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/open-conduit/open-conduit/main/install.sh | sh
```

Set `OPEN_CONDUIT_VERSION=v7.20.0` (or another tag) to install a particular release, and `BIN_DIR` or `INSTALL_DIR` to change where the link and the binaries go.

## Container image

Each release also publishes an image, `ghcr.io/open-conduit/open-conduit`, for Kubernetes, ECS, Nomad or plain Docker. It holds the daemon, `os`, the bundled packages, git, Node and Claude Code, and runs `serve` as an unprivileged user with its state on one volume. [Run it on a cluster](/open-conduit/guides/headless/) covers it.

## From source

You need Go 1.27.3 or later, Git and Make:

```sh
git clone https://github.com/open-conduit/open-conduit.git
cd open-conduit
make build                 # writes bin/open-conduit and bin/os
make packages              # builds each package into dist/packages/NAME: setup, github, slack, claude-code, codex, antigravity, shell and the rest
cp bin/open-conduit bin/os /usr/local/bin/   # or anywhere on your PATH, side by side
open-conduit extension install dist/packages/setup
open-conduit extension install dist/packages/github        # and each other package you use,
open-conduit extension install dist/packages/claude-code   # or codex or antigravity, to run agents on those
```

## Upgrading

```sh
open-conduit upgrade --check   # say whether a newer release is out
open-conduit upgrade           # install it
```

`upgrade` downloads the latest release for this machine, verifies the signature on the release's `checksums.txt` (made by the release workflow on `main`; no `cosign` needed), checks the archive against that list and replaces `open-conduit`, the `os` beside it and the bundled `extensions/` directory, wherever they are installed. Packages you installed yourself, in the config directory, are left alone. If the [background service](/open-conduit/guides/background-service/) is running, it then restarts it on the new version; pass `--no-restart` to leave that to you. A daemon you started with `open-conduit serve` keeps the old version until you restart it. If the signature is missing or doesn't verify, nothing is installed. `--version 2.0.0` installs a particular release; one from before v1.15.0 has no signature, and needs `--allow-unsigned` as well to install on its checksum alone.

When a release changes the stored record format, `upgrade` and `upgrade --check` say so first. The daemon's first start on it then takes and verifies a backup before it answers, which can take a few minutes on a large database. `open-conduit service status` says how it is getting on; don't restart it meanwhile ([the bundle taken before an upgrade](/open-conduit/architecture/recovery/#the-bundle-taken-before-an-upgrade)).

A Homebrew install belongs to Homebrew: `upgrade` tells you to run `brew upgrade --cask open-conduit` instead.

The web view says when a newer release is out, in the status line along the bottom, and its Update page installs it the same way for an admin (see [the web view](/open-conduit/guides/operating/#the-web-view)).

Next: the [quick start](/open-conduit/start/quick-start/) takes you from here to an agent working one GitHub issue you chose. To have an agent set it up with you instead, run `open-conduit init --with claude` (or `--with codex`, or `--with agy`), or [set it up in the browser](/open-conduit/start/quick-start/#set-it-up-in-the-browser).
