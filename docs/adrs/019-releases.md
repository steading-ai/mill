---
status: accepted
date: 2026-12-14
---

# mill is released the way skift is: a plain tag becomes an immutable, attested release that carries its rpms, image and compose file, and a tap pulls it

## Context and Problem Statement

mill has never been released. It has a tag, `v0.1.0`, with no GitHub release behind it. What it publishes is the main-branch image ([Publishing §What the image carries](../publishing.md#what-the-image-carries)), which is a set of files for another repository's CI and not something a person installs. `make package` builds an rpm from a checkout, with no attestation and no fixed timestamps.

skift already answers how a Steading component is released. Its [ADR-011](https://github.com/steading-ai/skift/blob/main/docs/adrs/011-releases-are-immutable-and-attested.md) makes a release immutable and attested, and its [ADR-017](https://github.com/steading-ai/skift/blob/main/docs/adrs/017-release-channels-and-packages.md), which holds for every component, adds plain versions, the `edge` and `stable` channels, and signed rpms from [pkgs.stead.ing](https://pkgs.stead.ing). mill differs from skift in three ways:

- It isn't one static binary. A worker spawns the harness sidecar, a Node program whose dependencies include the Claude Agent SDK's native command, chosen per operating system and CPU ([Architecture §Skill steps](../architecture.md#skill-steps-the-harness-adapter)).
- A worker clones with git and runs the sidecar with node, so an image that holds only files can't run one.
- It should build for macOS, but nobody has checked yet that it works there.

What does a mill release carry, what runs it, and which platforms are verified?

## Decision Drivers

- Every artifact can be checked back to the workflow and commit that built it
- The binary in an rpm, an image or a formula is a binary a release archive holds
- One commit always builds the same bytes
- mill's release holds no credential for another repository
- Installing from a package, a tap or a compose file needs no checkout and no toolchain
- No platform is called verified until something has verified it

## Considered Options

1. skift's release process, with the sidecar in every archive and package, and a tap that pulls
2. Release the binary alone
3. A tap that the release pushes to

## Decision Outcome

Chosen option: **skift's release process, with the sidecar in every archive and package, and a tap that pulls**. It is the only option in which every install gives you a working worker.

### 1. What carries over from skift

ADR-011 and ADR-017 hold as written. A release is a plain `vX.Y.Z` tag that matches `make version`. `make release` builds it as a goreleaser snapshot, and the workflow drafts it, signs a packslip manifest, and publishes it immutable. The image is pushed by digest before the draft and tagged after publication. A release moves `edge`, and pkgs.stead.ing's promotion moves `stable`, `latest` and `X.Y`. A version that fails after publication is spent, and the fix is the next patch. A rehearsal is `make release`, not a pre-release tag. The first release is `v0.2.0`, the next minor version after `v0.1.0`.

### 2. What a release carries

- **Four archives**, `mill_<version>_<os>_<arch>.tar.gz`, for linux and darwin on amd64 and arm64. Each holds `mill`, `sidecar/` resolved for that platform, `workflows/`, `rates.yaml`, `README.md` and `LICENSE.md`, every timestamp the commit's.
- **A CycloneDX SBOM** per archive, attested against it.
- **Two rpms**, x86_64 and aarch64, built around the binary and sidecar of the matching linux archive and attested.
- **`docker-compose.yaml`**, which runs mill, skift and PostgreSQL, naming this release's image as `<version>@sha256:<digest>`.
- **`SHA256SUMS`** over all of the above, and **`packslip.sigstore.json`**, which mise installs from.

### 3. The image runs the worker

The release image and the main-branch image come from one `packaging/Containerfile`, built on a base that already has node and git, pinned by digest, so building an arm64 image only copies files and needs no emulation. It runs as uid 65532, as skift's does, and keeps every path its consumer uses.

### 4. Homebrew is a pull

A tap, `steading-ai/homebrew-tap`, generates its formula from mill's newest release once each archive's attestation verifies against mill's release workflow at that tag. pkgs.stead.ing makes the same check for rpms. mill's release never writes to the tap.

### 5. Verified on Linux only

Verification installs the rpm on Fedora, runs the image, and installs with mise. The tap's check installs the formula on Linux. darwin archives ship and the formula covers them, but no macOS runner checks them, so a macOS install is unverified.

### Consequences

- **Good**: dnf, Homebrew, compose and mise each install a mill whose worker runs, from attested bytes.
- **Bad**: archives and rpms are hundreds of megabytes, because each carries the SDK's native command.
- **Bad**: the image is much larger than the `scratch` one it replaces.
- **Bad**: a release reaches the tap on the tap's schedule.
- **Neutral**: the rpm still installs `/etc/mill/config.yaml` and `/etc/mill/env` as configuration, against Steading's rule that every default lives in the binary. Changing that changes mill's configuration, which is separate work.

## Rejected Options

### Release the binary alone

A mill installed that way can't run a skill step until someone builds the sidecar from a checkout, the step packaging exists to remove.

### A tap that the release pushes to

goreleaser can write a formula and push it, but only with a token for another repository in mill's release. ADR-011 keeps release jobs to the least they need, and pkgs.stead.ing already shows the other way: the consumer pulls and verifies.
