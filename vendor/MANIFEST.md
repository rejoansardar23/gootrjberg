# Vendored Git sources

These source snapshots come from the standalone repositories at the commits below. The copies retain the upstream licenses and notices. Refresh a copy by exporting the intended commit from its standalone repository and updating the pin here.

| Snapshot                   | Standalone repository                                                                | Pinned commit                              | License                                        | Use                                                                                                    |
| -------------------------- | ------------------------------------------------------------------------------------ | ------------------------------------------ | ---------------------------------------------- | ------------------------------------------------------------------------------------------------------ |
| `vendor-gootenberg-lok/`   | [vendor-gootenberg-lok](https://github.com/rejoansardar23/vendor-gootenberg-lok)     | `6522f39685f42b3ee8ea46b20b17e7ff5ea285af` | MIT                                            | Docker builds the LibreOfficeKit CLI from this source.                                                 |
| `vendor-gootenberg-litho/` | [vendor-gootenberg-litho](https://github.com/rejoansardar23/vendor-gootenberg-litho) | `23482dba4136f1a8560f0a12a40a9555f187aac3` | AGPL-3.0 and accompanying third-party licenses | The local Go module replacement supplies PDF operations and is available to the Docker build of `lok`. |

## Dependency scope

These are the only direct Git sources used to build and test gootrjberg. Go registry modules, operating system packages, and container images continue to come from their respective registries.

The litho snapshot includes pre-generated PDF resources. Its separate corpus provisioning and regeneration tools can download source files, release assets, and fixtures from upstream repositories. Building and testing gootrjberg does not run those tools.
