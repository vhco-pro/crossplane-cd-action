# Crossplane CD

The [action](action.yml) packages a checked Crossplane bundle, verifies the registry content, signs its digest and creates a GitHub Release.

## Package choices

| Format | Delivery |
| --- | --- |
| `helm` | Chart packaged with the tag version and rendered again for comparison with the checked manifests |
| `oci` | One compressed OCI layer containing `install.yaml` |
| `raw` | The OCI package plus a directly downloadable `install.yaml` |
| `xpkg` | Crossplane Configuration built from the checked manifests and a source `crossplane.yaml` declaring Function dependencies |

## Release contract

Check out the exact stable `vX.Y.Z` tag with full history. Pass `source`, `bundle` and `tag`. The bundle contains `install.yaml` and `docs/`. The default registry repository is `ghcr.io/<owner>/<source-name>`. A custom repository takes its own `registry-username` and `registry-token`.

The job needs `contents: write`, `packages: write` and `id-token: write`. The [registry code](internal/cd/registry.go) compares existing content before reuse. Cosign verifies the workflow identity and issuer against the exact digest. The GitHub Release includes the package, its digest, documentation and checksums. The registry signature covers the package. Documentation and checksums are separate attachments.

The [shared workflow](https://github.com/vhco-pro/crossplane-release-workflow/tree/feat/crossplane-toolkit) shows how the checked bundle reaches this action.

## Local verification

Run `./scripts/check` with Go 1.27.5, golangci-lint 2.14.0, govulncheck 1.8.0 and Gitleaks 8.21.2. The [tests](internal/cd/cd_test.go) cover release guards, package validation and retry behavior.
