# How to cut a release

This guide shows a maintainer how to release a version of mill: rehearse it, tag it, follow the run that publishes it, and recover when a run fails. [ADR-019](adrs/019-releases.md) says what a release carries and why. It holds mill to skift's release process, [skift's ADR-011](https://github.com/steading-ai/skift/blob/main/docs/adrs/011-releases-are-immutable-and-attested.md) and [ADR-017](https://github.com/steading-ai/skift/blob/main/docs/adrs/017-release-channels-and-packages.md). [CI](ci.md) describes each workflow.

You need push access to the repository, the [GitHub CLI](https://cli.github.com) signed in as someone who administers it, and a checkout with the tools `mise install` provides.

## Set the repository up, once

A repository that has released before has all of this.

1. Turn on [immutable releases](https://docs.github.com/en/code-security/concepts/supply-chain-security/immutable-releases), and check the answer is `true`:

   ```sh
   gh api -X PUT repos/steading-ai/mill/immutable-releases
   gh api repos/steading-ai/mill/immutable-releases --jq .enabled
   ```

2. Create an [environment](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments) named `release`, whose deployment branches and tags are limited to the branch `main` and the tags `v*`. Give it the four identifiers `release-notes.yml` exchanges the job's identity with: `ANTHROPIC_FEDERATION_RULE_ID`, `ANTHROPIC_ORGANIZATION_ID`, `ANTHROPIC_SERVICE_ACCOUNT_ID` and `ANTHROPIC_WORKSPACE_ID`, as variables. None is a secret. They are skift's: its federation rule admits any workflow in the `steading-ai` organization. [skift's releasing guide](https://github.com/steading-ai/skift/blob/main/docs/releasing.md#set-the-repository-up-once) says how to write a rule of your own.

3. List mill in [pkgs.stead.ing's `components.toml`](https://github.com/steading-ai/pkgs.stead.ing/blob/main/components.toml), naming this repository, `.github/workflows/release.yml` and the image `ghcr.io/steading-ai/mill`. pkgs.stead.ing takes nothing it does not list.

4. On the [`ghcr.io/steading-ai/mill` package's settings page](https://github.com/orgs/steading-ai/packages/container/mill/settings), make the package public, so that anyone can pull the image, `verify-release.yml` included. Under **Manage Actions access**, add `steading-ai/pkgs.stead.ing` with the role **Write**, so that its `publish` workflow can move `stable`, `latest` and `X.Y`. Without that access, its `images` job fails once a mill build first reaches `stable`. GitHub has no API for either setting.

5. Optionally, give the repository the steading-pkgs-dispatch App's client id as the variable `PKGS_DISPATCH_CLIENT_ID`, and its private key as the secret `PKGS_DISPATCH_PRIVATE_KEY`. `release.yml` then starts pkgs.stead.ing's sync as soon as a release is published. Without them, the dispatch is skipped, and pkgs.stead.ing's schedule picks the release up within 15 minutes.

## Choose the version

A person chooses the version. It is a plain `X.Y.Z` with no pre-release part, and the tag is that version with a `v` in front. While mill is at 0.x, take a new minor version for a change that can break an operator's configuration, a workflow definition, or a CLI command a script relies on, and a patch version for anything else.

To see which image tags the release will set, given the versions already tagged: the version itself, and `edge` unless a later version is tagged. `stable`, `latest` and `X.Y` move only when pkgs.stead.ing promotes the build.

```sh
git fetch --tags
make -s image-tags VERSION=<version>
```

## Rehearse it

Build what the release will upload, on your own machine:

```sh
make release VERSION=<version>
```

The four archives, their SBOMs, an rpm for each linux architecture and `SHA256SUMS` land in `dist/release/`. It is the build the workflow runs, and two runs of it produce the same archives and rpms byte for byte.

## Tag the release

Tag the commit you mean to release, on `main`, and push the tag:

```sh
git tag -a v<version> -m v<version> <commit>
git push origin v<version>
```

The build refuses a tag that is not the version `make version` computes. Follow the run:

```sh
gh run list --workflow release.yml --limit 1
gh run watch <run id> --exit-status
```

## What the run does

The jobs of `release.yml`, in order:

- `build` checks the tag is a plain version, the one the Makefile computes. It runs `make release` from the tree as tagged, then attests each archive's provenance and SBOM and each rpm's provenance.
- `image` has `release-image.yml` build the image from the linux archives, push it by digest under no tag, check that it reports the version, and attest it.
- `compose` renders `docker-compose.yaml` with the image pinned to that digest, and adds it to `SHA256SUMS`.
- `draft` refuses an incomplete set of files, then puts every file on a draft release.
- `sign` signs the packslip manifest mise installs from.
- `publish` adds the manifest and publishes the draft. From here the release is immutable.
- `dispatch` asks pkgs.stead.ing to sync now, when the repository holds the App's credentials.
- `tag-image` gives the image the tags `make image-tags` prints, and refuses a version that is already tagged.
- `notes` has `release-notes.yml` replace the generated notes with written ones. Nothing waits on it.
- `verify` has `verify-release.yml` check the published release from outside. It installs the rpm on Fedora, runs the image, and installs with mise on both Linux architectures.

Outside this repository, two things follow the release. pkgs.stead.ing verifies each rpm's attestation, signs it and serves it in `edge`, and promotes it to `stable` later. [steading-ai/homebrew-tap](https://github.com/steading-ai/homebrew-tap)'s `bump.yml` verifies each archive the same way and moves the formula, within six hours, or at once when dispatched:

```sh
gh workflow run bump.yml -R steading-ai/homebrew-tap -f tag=v<version>
```

## If the run fails

**Before `publish`**, nothing is published. The run leaves the tag, a draft release if `draft` got that far, and an image under no tag, which nothing refers to. Delete the draft and its tag, fix the cause on `main`, and tag again: a version that was never published is still free.

```sh
gh release delete v<version> --cleanup-tag --yes
```

If there is no draft, delete the tag alone, with `git push origin --delete v<version>`.

**After `publish`**, the release exists and cannot change, so its version is spent. A fix ships as the next version. A job after `publish` that failed, such as `tag-image`, `notes` or `verify`, can be re-run from the run's page. `verify-release.yml` can also be dispatched for any tag.
