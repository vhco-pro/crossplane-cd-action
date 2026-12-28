# Crossplane CD

The diagram shows the path through the review branch.

| ID | Label | Parent ID | Status | Evidence |
| --- | --- | --- | --- | --- |
| input | Checked bundle | 1 | documented | `internal/cd/package.go:41-65` |
| package | Build package | 1 | documented | `internal/cd/package.go:66-83` |
| registry | OCI registry | 1 | documented | `internal/cd/registry.go:117-147` |
| digest | Check content | 1 | documented | `internal/cd/registry.go:200-256` |
| sign | Cosign | 1 | documented | `internal/cd/registry.go:350-367` |
| release | GitHub Release | 1 | documented | `action.yml:96-107` |

| ID | Source ID | Target ID | Label | Status | Evidence |
| --- | --- | --- | --- | --- | --- |
| e0 | input | package | Build | documented | `internal/cd/package.go:66-83` |
| e1 | package | registry | Publish | documented | `internal/cd/registry.go:117-147` |
| e2 | registry | digest | Fetch | documented | `internal/cd/registry.go:200-256` |
| e3 | digest | sign | Match | documented | `internal/cd/registry.go:350-367` |
| e4 | sign | release | Verify | documented | `action.yml:96-107` |

## Unresolved

The review branches have local execution evidence. A hosted run remains pending.
