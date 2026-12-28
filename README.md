# Crossplane CD

The [action](action.yml) packages a checked Crossplane bundle, verifies the registry content, signs its digest and creates a GitHub Release. It can also record GitHub build provenance for the package and release files.

## Architecture

![CD compares registry content and verifies a Cosign signature before creating the GitHub Release.](docs/architecture/architecture.svg)

[Editable draw.io diagram](docs/architecture/architecture.drawio) · [Source references](docs/architecture/brief.md)

## Package choices

| Format | Delivery |
| --- | --- |
| `helm` | Chart packaged with the tag version and rendered again for comparison with the checked manifests |
| `oci` | One compressed OCI layer containing `install.yaml` |
| `raw` | The OCI package plus a directly downloadable `install.yaml` |
| `xpkg` | Crossplane Configuration built from the checked manifests and a source `crossplane.yaml` declaring Function dependencies |

## Release contract

Check out the exact stable `vX.Y.Z` tag with full history. Pass `source`, `bundle` and `tag`. The bundle contains `install.yaml` and `docs/`. The default registry repository is `ghcr.io/<owner>/<source-name>`. A custom repository takes its own `registry-username` and `registry-token`.

The job needs `contents: write`, `packages: write` and `id-token: write`. The [registry code](internal/cd/registry.go) compares existing content before reuse. Cosign checks that the signature for the exact digest comes from the workflow that defines the release job and names the calling repository and release tag. The GitHub Release includes the package, its digest, documentation and checksums. The registry signature covers the package. Documentation and checksums are separate attachments.

The [shared workflow](https://github.com/vhco-pro/crossplane-release-workflow/tree/feat/crossplane-toolkit) shows how the checked bundle reaches this action.

### Verify GitHub provenance

Set `github-provenance: 'true'` on public repositories or on private or internal repositories with GitHub Enterprise Cloud. Grant the job `attestations: write` in addition to `id-token: write`. The action registers attestations with GitHub after it verifies the registry digest and before it creates the Release. The attestations belong to the calling repository. The default is off so a repository can release with Cosign signing on any supported GitHub plan.

After downloading a release file, verify it with `gh attestation verify <file> --repo <owner>/<repo>`. For a registry package, use `gh attestation verify oci://<repository>@<digest> --repo <owner>/<repo>` and take the digest reference from `digest.txt`. Authenticate to the registry first if the package is private. See [GitHub's artifact attestation guide](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations/use-artifact-attestations).

## Command interface

The [Go entry point](cmd/crossplane-cd/main.go) accepts one operation per action step. `package` creates the checked archive, `publish` verifies delivery and prepares release files, and `cleanup` removes the temporary directories. The action passes values through environment variables. A command framework becomes useful when people need to discover and run a larger set of commands interactively.

## Local verification

Run `./scripts/check` with Go 1.27.5, golangci-lint 2.14.0, govulncheck 1.8.0 and Gitleaks 8.21.2. The [tests](internal/cd/cd_test.go) cover release guards, package validation and retry behavior.
