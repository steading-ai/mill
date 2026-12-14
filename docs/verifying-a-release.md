# How to verify a release

This guide shows how to check that what you downloaded from a mill release is what this repository's release workflow built, and what is inside it: an archive, an rpm, the release as a whole, the image, and an SBOM.

If you install with mise's `packslip:` backend, mise checks the archive for you: it verifies the release's signed manifest and pins who signed it. The Homebrew tap and pkgs.stead.ing make the archive and rpm checks below before a formula or a package reaches you ([How to install mill](install.md)).

You need the [GitHub CLI](https://cli.github.com), signed in, and `jq` to read an SBOM. In the commands, `<version>` is the release's version without its `v`, and `<os>_<arch>` is `linux_amd64`, `linux_arm64`, `darwin_amd64` or `darwin_arm64`.

## Check an archive

```sh
gh attestation verify mill_<version>_<os>_<arch>.tar.gz --repo steading-ai/mill --signer-workflow steading-ai/mill/.github/workflows/release.yml --source-ref refs/tags/v<version>
```

It succeeds only when `release.yml` in this repository built that file from that tag. GitHub documents the command under [artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations).

An archive holds `mill`, `sidecar/` with its production dependencies for that platform alone, `workflows/`, `rates.yaml`, `README.md` and `LICENSE.md`.

## Check an rpm

A release carries an rpm for `x86_64` and one for `aarch64`, named `mill-<version>-1.<arch>.rpm`. Each holds the `mill` and the sidecar that are in the linux archive for its architecture. Check one as you would an archive, refusing any built off a GitHub-hosted runner, as pkgs.stead.ing does:

```sh
gh attestation verify mill-<version>-1.<arch>.rpm --repo steading-ai/mill --signer-workflow steading-ai/mill/.github/workflows/release.yml --source-ref refs/tags/v<version> --deny-self-hosted-runners
```

pkgs.stead.ing signs a release's rpm with the Steading key without changing its header or payload. [skift's guide](https://github.com/steading-ai/skift/blob/main/docs/verifying-a-release.md#check-an-rpm-from-pkgssteading) shows how to compare the two for any component.

## Check the release

GitHub attests a release when it is published, recording its tag, its commit and its assets:

```sh
gh release verify v<version> --repo steading-ai/mill
gh release verify-asset v<version> <file> --repo steading-ai/mill
sha256sum --check --ignore-missing SHA256SUMS
```

`SHA256SUMS` covers every asset but `packslip.sigstore.json`, the manifest mise reads.

## Check the image

A release names its image in its `docker-compose.yaml`, as `ghcr.io/steading-ai/mill:<version>@sha256:<digest>`. Check the compose file is the release's, read the digest from it, and verify the image by that digest:

```sh
gh release verify-asset v<version> docker-compose.yaml --repo steading-ai/mill
grep 'image: ghcr.io/steading-ai/mill' docker-compose.yaml
gh attestation verify oci://ghcr.io/steading-ai/mill@sha256:<digest> --repo steading-ai/mill --signer-workflow steading-ai/mill/.github/workflows/release-image.yml --source-ref refs/tags/v<version>
```

The image's signer is `release-image.yml`, the workflow that pushes it. The image is built from the release's linux archives, so its `mill` and sidecar are the archives' own. Run it by the same digest, as the compose file does.

## Read an SBOM

Each archive has a CycloneDX SBOM beside it, `mill_<version>_<os>_<arch>.cdx.json`, listing the binary's Go modules and the sidecar's npm packages for that platform:

```sh
jq -r '.components[] | "\(.name) \(.version)"' mill_<version>_<os>_<arch>.cdx.json
```

To print the SBOM the release workflow attested for an archive:

```sh
gh attestation verify mill_<version>_<os>_<arch>.tar.gz --repo steading-ai/mill --signer-workflow steading-ai/mill/.github/workflows/release.yml --predicate-type https://cyclonedx.org/bom --format json --jq '.[0].verificationResult.statement.predicate'
```

The image's SBOM is attested the same way: give the command the `oci://` reference and `release-image.yml` as the signer.
