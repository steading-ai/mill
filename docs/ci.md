# CI

Ten workflows live here, and two more in [steading-ai/homebrew-tap](https://github.com/steading-ai/homebrew-tap) follow mill's releases.

[check.yml](../.github/workflows/check.yml) runs on every pull request and every push to `main`. It runs `make lint`, then `make test`: every spec, including the ones that need PostgreSQL (through testcontainers on the runner's Docker), the release build, the image and the rpm. It builds the `skift` that `go.mod` pins from a checkout of skift at that commit, since some specs start a real `skift serve`. `MILL_REQUIRE_FIXTURES=1` turns a spec that would skip for a missing fixture into a failure. It ends with `make lint-contract`, the proto compatibility report, which never fails the job ([proto/README.md](../proto/README.md)). Where the runner has a systemd user session, the local workspace's step-boundary specs run in scope mode, and otherwise in process-group mode.

[publish.yml](../.github/workflows/publish.yml) runs on every push to `main`. It builds each architecture's tree with `make image-tree-<arch>` and pushes a multi-arch image from [packaging/Containerfile](../packaging/Containerfile) to GHCR, tagged with the commit and `main`. It publishes and checks nothing. [Publishing](publishing.md) says who reads it.

[site.yml](../.github/workflows/site.yml) builds [mill.stead.ing](https://mill.stead.ing/) from `site.yaml`, `README.md` and `docs/`. A pull request builds the site without publishing it, and a push to `main` publishes.

[actions-lock.yml](../.github/workflows/actions-lock.yml) fails when [actions.lock](../.github/workflows/actions.lock), which pins the commit behind every action the workflows use, no longer matches them. `gh actions-lock` rewrites it, and Renovate regenerates it with each action it updates.

[release-please.yml](../.github/workflows/release-please.yml) runs on every push to `main`: it keeps the release pull request up to date, and tags the commit that merges it, which starts `release.yml`. It acts as a GitHub App, and does nothing where none is set up ([How to cut a release](releasing.md#release-from-a-pull-request)).

[pr-title.yml](../.github/workflows/pr-title.yml) fails a pull request whose title is not a conventional commit, because the squash merge makes the title the commit release-please reads.

[release.yml](../.github/workflows/release.yml) runs when a `v*` tag is pushed. It builds the archives, their SBOMs, the rpms and the checksums with `make release` and attests each archive and rpm. It has `release-image.yml` push the image by digest, and renders `docker-compose.yaml` pinned to that digest. Then it puts every file on a draft release, signs a packslip manifest, and only then publishes, because a published release is immutable. After publication it tags the image with what `make image-tags` prints. It starts pkgs.stead.ing's `publish` workflow when the repository holds the steading-pkgs-dispatch App's credentials, has `release-notes.yml` write the notes, and has `verify-release.yml` check the result. [How to cut a release](releasing.md) is the maintainer's guide to it, and [ADR-019](adrs/019-releases.md) has the reasons.

[release-image.yml](../.github/workflows/release-image.yml) runs only when `release.yml` calls it. It unpacks the release's linux archives with `make release-image-tree-<arch>` and builds the image from them. It pushes the image by digest under no tag, checks that it reports the version, and attests its provenance and CycloneDX SBOM in the registry.

[verify-release.yml](../.github/workflows/verify-release.yml) checks a published release from outside:

- GitHub's attestation of the release, and the checksums.
- Each archive's provenance and SBOM attestations, and each rpm's provenance, made on a GitHub-hosted runner.
- The image's attestations, and that the compose file pins the digest the image's tags resolve to and that the image runs.
- An install of the x86_64 rpm on Fedora, including the sidecar starting under Fedora's node.
- An install with mise on linux/amd64 and linux/arm64.

No leg runs on macOS. `release.yml` calls it last, and it can be dispatched for any tag. [How to verify a release](verifying-a-release.md) shows the same checks by hand.

[release-notes.yml](../.github/workflows/release-notes.yml) writes a published release's notes with [communiqué](https://communique.jdx.dev), configured by [communique.toml](../communique.toml). The repository stores no model credential. The job exchanges its GitHub identity for a short-lived Anthropic token by [workload identity federation](https://platform.claude.com/docs/en/manage-claude/workload-identity-federation), naming the identifiers the `release` environment holds. With `dry_run` it writes the notes to the job summary and leaves the release as it is.

## Runners

`check.yml` runs on a Blacksmith runner, with sticky disks for mise, the pnpm store and golangci-lint's cache. Every workflow that publishes runs on GitHub's own runners and restores no cache: what it builds is published, and pkgs.stead.ing refuses an rpm attested on any other kind of runner. Specs at the repository root hold both rules, along with each workflow's permissions and the order of the release's jobs.

## The tap

[bump.yml](https://github.com/steading-ai/homebrew-tap/blob/main/.github/workflows/bump.yml) runs every six hours and on dispatch. It takes mill's newest release and verifies each archive against the release and against `release.yml`'s attestation at the tag. It renders `Formula/mill.rb`, installs and tests it on Linux, and pushes it. [check.yml](https://github.com/steading-ai/homebrew-tap/blob/main/.github/workflows/check.yml) installs and tests the formula on every change to the tap.
