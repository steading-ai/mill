# How to install mill

This guide shows how to install mill beside a skift it works from, and ends with `mill doctor`, which says what the install still lacks. Pick the way in that fits the host, then [configure the worker](#configure-the-worker).

| You have | Install mill |
|----------|--------------|
| A Fedora host that runs services under systemd | [From the rpm](#from-the-rpm) in pkgs.stead.ing, which keeps it current. |
| A Linux host with Docker or Podman | [In containers](#in-containers), with skift beside it. |
| Homebrew | [From the tap](#from-homebrew). |
| mise | [With mise](#with-mise). |

Every release also carries its archives and rpms on its [release page](https://github.com/steading-ai/mill/releases). [How to verify a release](verifying-a-release.md) checks any of them by hand. Linux is the only platform any check covers. The darwin archives and the formula's macOS branches ship, but nothing has verified them yet ([ADR-019](adrs/019-releases.md)).

Whichever you choose, mill needs a skift it can reach, by socket or by address, and a skift principal for the account it runs as: an `agent` principal of its own, or your own `user` principal ([Domain model §Principal](domain-model.md#principal)). The skift must be v0.5.4 or later. For an `agent` it must be v0.6.0 or later, the first release that takes usage reports from one. A worker also needs `node` for its sidecar and `git` for its clones. The rpm, the image and the formula bring both.

## From the rpm

Add the pkgs.stead.ing repository and choose a channel, as [skift's deployment guide](https://github.com/steading-ai/skift/blob/main/docs/deploying.md) describes. mill uses the same repository and key. Then:

```sh
sudo dnf install mill
```

The package installs the following:

- `/usr/bin/mill`.
- The sidecar under `/usr/lib/mill/sidecar`.
- The workflows under `/usr/share/mill/workflows`.
- The rate table at `/usr/share/mill/rates.yaml`.
- A system unit, `mill.service`, running as a `mill` account the package creates.
- `/etc/mill/config.yaml`, on the `local` workspace backend, naming those paths.
- `/etc/mill/env`, mode 0600, for `DATABASE_URL`.

Both files under `/etc/mill` are kept across upgrades once you change them. The unit's own comments say how to deliver the model and forge credentials, and how to run mill as the operator's account with a drop-in, which is what makes mill the operator's skift principal ([Domain model §Principal](domain-model.md#principal)). [Architecture §Deployment](architecture.md#deployment) describes the whole layout.

Set `DATABASE_URL` in `/etc/mill/env`, then [configure the worker](#configure-the-worker) and start it:

```sh
sudo systemctl enable --now mill.service
```

## In containers

You need a container runtime that runs Compose files, such as [Docker Compose](https://docs.docker.com/compose/install/) or [Podman Compose](https://docs.podman.io/en/latest/markdown/podman-compose.1.html). The compose file runs mill, skift, and a PostgreSQL for each. It is for trying mill and setting it up quickly, not a production deployment.

Download the compose file of the release you are installing, and the settings template that goes with it:

```sh
curl -fsSLO https://github.com/steading-ai/mill/releases/download/v<version>/docker-compose.yaml
curl -fsSL -o mill.env https://raw.githubusercontent.com/steading-ai/mill/v<version>/contrib/mill.env.example
```

The release's compose file pins mill's image as `<version>@sha256:<digest>`, and skift's the same way. [How to verify a release](verifying-a-release.md#check-the-image) checks the file and the image. Fill in `mill.env`: each variable has a comment saying what it is. Leave `MILL_IMAGE` empty, because a release's compose file names its own image.

Start the stack. Then create skift's organization and the principal mill runs as, and a project with the repository mill delivers to:

```sh
docker compose --env-file mill.env up -d
docker compose --env-file mill.env run --rm skift skift admin bootstrap 65532 <organization>
docker compose --env-file mill.env exec skift skift project create <project> --vcs-url <repository>
```

`65532` is the uid both images run as, so mill is the principal that bootstrap creates, a `user`. To run mill as an `agent` instead, which holds no authority over your gates, bootstrap yourself first under your own uid and then mill, which joins your organization:

```sh
docker compose --env-file mill.env run --rm skift skift admin bootstrap <your-uid> <organization>
docker compose --env-file mill.env run --rm skift skift admin bootstrap --kind agent 65532 <organization>
```

A uid already bootstrapped as one kind is refused as another, so choose before the first start. Set `MILL_PROJECT` in `mill.env` to the project's slug, and restart mill:

```sh
docker compose --env-file mill.env restart mill
```

The compose file writes mill's settings to `/etc/mill/config.yaml` in the container, so `docker compose --env-file mill.env exec mill mill doctor` probes what the service runs with. With podman, `podman compose` takes the same arguments.

## From Homebrew

```sh
brew install steading-ai/tap/mill
```

The formula comes from [steading-ai/homebrew-tap](https://github.com/steading-ai/homebrew-tap). The tap moves it to a new release only once that release's archives have verified against mill's release workflow. The formula depends on Homebrew's `node`, and its `mill` already knows where its sidecar is. The workflows are under `$(brew --prefix)/share/mill/workflows`.

## With mise

```sh
mise use -g packslip:github.com/steading-ai/mill
```

mise's [packslip backend](https://mise.jdx.dev/dev-tools/backends/packslip.html) verifies the release's signed manifest and pins who signed it. `mise use -g github:steading-ai/mill` installs the same archive through its [github backend](https://mise.jdx.dev/dev-tools/backends/github.html). mise holds a release back until it is a day old, its [minimum release age](https://mise.jdx.dev/configuration/settings.html#minimum_release_age): name the version, `@<version>`, to install one sooner.

The archive holds `mill`, `sidecar/`, `workflows/` and `rates.yaml` side by side. A worker runs its sessions in another repository's checkout, so tell it where the sidecar is:

```sh
export MILL_SIDECAR="$(mise where packslip:github.com/steading-ai/mill)/sidecar/dist/main.js"
```

`node` and `git` come from wherever the host has them.

## Configure the worker

A worker's settings are a YAML file whose keys are the long flag names: `/etc/mill/config.yaml` for the rpm and the containers, `~/.config/mill/config.yaml` otherwise ([Tools §Configuration](tools.md#configuration) has every key). At the least it names what to claim and where skift is:

```yaml
project: [<project>]
skift-socket: /run/skift/skift.sock
forge: github
workflows-root: <the installed workflows directory>
```

A skift on another host, reached over a tailnet, is named by address in place of the socket:

```yaml
skift-address: http://<hostname>.<tailnet>.ts.net
```

Use one or the other: [Tools §Configuration](tools.md#configuration) has what happens when both are set. Mill sends no credential over an address, because skift knows a caller by its tailnet node: ask whoever runs that skift to bind this machine's node to the principal mill runs as. `$SKIFT_ADDRESS` and `--skift-address` say the same.

An address is weaker isolation than a socket. Any process on this host that can reach it acts as that principal, sessions included, and mill does not prevent it ([Sandbox §Credentials](sandbox.md#credentials)).

### If you already export `$SKIFT_ADDRESS`

Earlier versions of mill ignored `$SKIFT_ADDRESS`, which skift's own CLI also reads. Mill now reads it, so check any shell or unit that sets it before you upgrade:

- **You also name a socket**, with `skift-socket` in the file or `$SKIFT_SOCKET`. Commands that dial skift (`run`, `work`, `serve --work`, `restart`, `sweep`, `explain`, `doctor` and `mcp`) now refuse until you keep one, or pass `--skift-socket` or `--skift-address`. For `mcp` that means a session's mill tools do not start. A command that already passes `--skift-socket` is unaffected.
- **You name no socket**, and mill was using the default `/run/skift/skift.sock`. Mill now uses the address. To stay on the socket, pass `--skift-socket /run/skift/skift.sock`.

The log line `claiming from skift` names the one a worker uses, before its first claim.

Usage is priced from `rates.yaml`, read from `/usr/share/mill/rates.yaml`. A Homebrew or mise install has no file there. Copy its entries under `rates:` in the configuration, or a run's cost reads as nothing.

## Check it works

```sh
mill doctor
```

It probes, among other things, the socket, the schema, skift, the sidecar, the signing key, the forge, the workspace and the gateway, and says how to fix each probe that fails ([Tools §doctor](tools.md#doctor)). Until the first run, the signing probe fails because mill has not yet made its commit signing key. Once it has, add the public key the probe names to the repository's `allowed_signers`.

Stuck on a step this guide doesn't cover? Ask on the [Steading Discord](https://discord.gg/BjCu2vHgX4).
