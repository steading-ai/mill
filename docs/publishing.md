# Publishing

What `.github/workflows/publish.yml` pushes, where, and how a consuming
repository reads it without a credential of its own.

## Why an image, and not a release asset

A release exists only for a tag, and a consumer testing against mill as it is on `main` needs a build of every commit. GHCR is also where another repository's workflow can read with nothing but its own `GITHUB_TOKEN`: a package grants a repository Actions access with the read role, and that grant is enough. [console#6](https://github.com/steading-ai/console/pull/6)'s browser suite starts a real `skift serve` and `mill serve` in its own CI this way, so mill publishes each commit as an image and console, the web UI's repository, pulls it.

## Image and tags

`ghcr.io/steading-ai/mill`, built for `linux/amd64` and `linux/arm64` on
every push to `main` — never on a pull request; the workflow is a publish,
not a check. Two tags move on each push:

- `:<sha>` — the full commit SHA, one tag per push, never reused.
- `:main` — moved to whatever `:<sha>` the latest push produced.

## What the image carries

It runs a worker (`packaging/Containerfile`), on a Debian base with the node and git a worker needs, pinned by digest:

| Path | What it is |
|---|---|
| `/usr/local/bin/mill` | the binary, stamped with the same version a local build of that commit would carry (`make version`) |
| `/usr/local/libexec/mill/sidecar` | the built harness sidecar and its production dependencies, named by `MILL_SIDECAR` |
| `/usr/local/share/mill/workflows` | the workflow definitions and skills |
| `/usr/share/mill/rates.yaml` | the model rate table |

It runs as uid 65532, with `HOME` at `/var/lib/mill`. `org.opencontainers.image.revision` carries the commit SHA it was built from. A consumer copies the files out, with `podman create` and `podman cp` or `oras`, or runs `mill` from the image directly. Nothing in the image starts a service.

A release's image is a different one: `release.yml` builds it from the release's own archives and tags it with the version ([How to cut a release](releasing.md)). Use that one to run mill; this one tracks `main`.

## The one-time access grant

Publishing the image is not the same as a consuming repository being able to read it: a person grants that once, by hand, in the package's own GitHub settings — this is a settings page, not an API, so it cannot be part of the workflow. On `ghcr.io/steading-ai/mill`'s package page: **Package settings → Manage Actions access → Add repository**, naming the consuming repository (`steading-ai/console`) with the **Read** role. Once granted, that repository's own `GITHUB_TOKEN` can `docker login ghcr.io` and pull the image in its own workflow, with no secret shared between the two repositories.
