# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Add `clusterCleaner.clearPreventDeletion` (`--clear-prevent-deletion`), off by default, which lets the cleaner remove the `giantswarm.io/prevent-deletion` label before deleting a cluster. Turn it on only for installations whose test clusters get the label by default. See [docs/prevent-deletion.md](docs/prevent-deletion.md).
- Record each removed label as a `PreventDeletionLabelRemoved` event on the Cluster and in the `prevent_deletion_cleared_total` metric, mention in the `ClusterMarkedForDeletion` warning that the label does not keep the cluster, and log each label a real run would remove in dry run.

### Changed

- Push images to the China registry asynchronously with the split China push.
- Leave GitOps-managed ConfigMaps of a cluster alone when deleting it.
- Leave clusters whose HelmRelease is suspended alone: deleting a suspended HelmRelease skips the Helm uninstall and would leave the cluster running.
- Skip a cluster whose Cluster or release carries the `giantswarm.io/prevent-deletion` label while the cleaner may not remove it, instead of starting an uninstall that Kyverno stops half way, and leave labelled ConfigMaps out of the delete.
- Mark a Cluster whose release the cleaner deleted with `cluster-cleaner.giantswarm.io/deleted-at` (and, with the switch on and outside `org-giantswarm`, the release with `cluster-cleaner.giantswarm.io/deleting`, so a failed mark is recovered), and retry what the deletion left behind until the Cluster is gone or 7 days have passed, deleting the Cluster itself if the uninstall left it. Outside dry run, read the Cluster from the API server and decide on the release and its OCIRepository as the API server has them, so a keep rule the cache has not seen counts and a release is never deleted twice, and leave clusters whose release someone else is deleting alone.
- Retry a failed release lookup with backoff instead of waiting for the next Cluster event.
- Log a cluster without an App or HelmRelease instead of skipping it silently, and log release names as namespace/name.
- Leave clusters whose HelmRelease a ResourceSet renders alone: flux-operator would render it again.
- Count `deletion_succeeded_total` once per delete of a cluster's release, not on every retry, and `deletion_pending_total` only for deleting clusters the cleaner has not marked as its own.
- Leave an OCIRepository outside the cluster's namespace alone when deleting a cluster.
- Reconcile Clusters on spec, label and annotation changes only, not on status-only updates.

### Fixed

- Delete clusters that carry the `giantswarm.io/prevent-deletion` label, which `kubectl gs template cluster` sets by default since v7.0.0, when `clusterCleaner.clearPreventDeletion` is on. The cleaner removes the label from the Cluster, its infrastructure and control plane objects, its HelmRelease or App, OCIRepository and ConfigMaps right before deleting them, as the Kyverno deletion-prevention policy refuses the deletes otherwise.
- Delete the ResourceSet and ResourceSetInputProviders that render a migrated cluster's OCIRepository when `clusterCleaner.clearPreventDeletion` is on, so the OCIRepository is not rendered again after the cleaner deletes it. The ResourceSet is deleted only if its inventory lists the OCIRepository and nothing else. The chart grants the permissions this needs only when the switch is on.
- Read a cluster and its release again right before the cleaner deletes them, and delete only while they did not change, so a keep-until label, ignore annotation, Flux label or suspend added during a pass is not missed when `clusterCleaner.clearPreventDeletion` is on.
- Do not count a cluster the cleaner marked in `deletion_ignored_total` on later passes, whatever keeps it: its keep rules, a GitOps-managed release that came back, or a label it may not remove.

## [0.13.0] - 2026-12-08

### Fixed

- Find the HelmRelease of a cluster through the Flux origin labels, so clusters whose HelmRelease sets a target namespace or release name are cleaned up.

### Removed

- Stop deleting the `<cluster>-default-apps` release.

## [0.12.0] - 2026-09-16

### Added

- Support deleting Flux HelmRelease-managed clusters, including their referenced OCIRepository (if not used by another HelmRelease).

### Changed

- Go: Update dependencies.

## [0.11.1] - 2026-03-26

### Fixed

- Fix `keep-until` label off-by-one error: clusters are now kept through the entire labeled date instead of being deleted on that date.

## [0.11.0] - 2026-02-18

### Changed

- Migrate to App Build Suite (ABS) for Helm chart building.
- Bump Cluster API to `v1beta2`.

## [0.10.2] - 2026-01-30

### Changed

- Build with up-to-date pipelines.
- Disable logger development mode to avoid panicking, use zap as logger.
- Fix linting issues.
- Go: Update dependencies.
- Go: Downgrade Cluster API to v1.10.5.

## [0.10.1] - 2024-07-02

### Changed

- Change the label used to detect whether the Cluster is Vintage or CAPI based.

## [0.10.0] - 2024-04-30

### Added

- Add CircleCI job to push `cluster-cleaner` to  CAPA,CAPZ,CAPV and CAPVCD app collection.

### Changed

- Ignore cluster from being deleted, if it is older than 7 days and does not have the `keep-until` label. This is to prevent the deletion of customer clusters in case this app is accidentally deployed to a production MC.

## [0.9.0] - 2024-02-15

### Changed

- Configure `gsoci.azurecr.io` as the default container image registry.
- Add toggle for PSPs.

## [0.8.0] - 2023-07-17

### Added

- Added required values for pss policies.

## [0.7.0] - 2023-07-04

### Fixed

- Add missing team label on servicemonitor.

## [0.6.1] - 2023-05-18

### Added

- Added test case for CAPI MC

### Changed

- Fixed logging
- Updated RBAC permissions for cleaning up CAPI cluster

## [0.6.0] - 2023-05-18

### Added

- Added support for CAPI cluster

## [0.5.1] - 2023-04-04

### Added

- Added the use of the runtime/default seccomp profile.

### Changed

- Change deletion timeout to 4 hours (was 10).
- Allowed more volumes in psp to prevent seccompprofile changes from spinning pods.
- Update to Go 1.19.

## [0.5.0] - 2022-06-02

### Added

- Ignore clusters if managed via `flux`.

### Changed

- Reconcile `v1beta1` Cluster CR's.

## [0.4.0] - 2022-03-24

### Added

- Support cleaning up of App-based clusters

## [0.3.0] - 2022-01-19

### Changed

- Change deletion timeout to 10 hours (was 8) to allow a test cluster to survive a full working day.

## [0.2.1] - 2021-12-09

### Fixed

- Fix reconciling.

## [0.2.0] - 2021-12-08

### Added

- Consider cluster deletion when `keep-until` label is set.

## [0.1.0] - 2021-12-07

### Added

- Metrics
- Dry run
- Helm chart
- Init



[Unreleased]: https://github.com/giantswarm/cluster-cleaner/compare/v0.13.0...HEAD
[0.13.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.11.1...v0.12.0
[0.11.1]: https://github.com/giantswarm/cluster-cleaner/compare/v0.11.0...v0.11.1
[0.11.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.10.2...v0.11.0
[0.10.2]: https://github.com/giantswarm/cluster-cleaner/compare/v0.10.1...v0.10.2
[0.10.1]: https://github.com/giantswarm/cluster-cleaner/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/giantswarm/cluster-cleaner/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/giantswarm/cluster-cleaner/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/giantswarm/cluster-cleaner/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/giantswarm/cluster-cleaner/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/giantswarm/cluster-cleaner/releases/tag/v0.1.0
