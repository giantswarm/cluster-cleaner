# The `giantswarm.io/prevent-deletion` label

`kubectl gs template cluster` sets `giantswarm.io/prevent-deletion: "true"` by default since v7.0.0, on the cluster's HelmRelease, OCIRepository and user-config ConfigMap, and, through the chart value `global.metadata.preventDeletion`, on the Cluster, the provider's infrastructure object (for example `AWSCluster`) and, for AKS, the `AzureASOManagedControlPlane`. The Kyverno policy `block-resource-deletion-if-has-prevent-deletion-label` refuses to delete anything that carries it, including the deletes Helm and Cluster API send while tearing a cluster down.

## `clusterCleaner.clearPreventDeletion`

Off by default. Turn it on only for installations whose test clusters get the label by default, such as the stable-testing management clusters.

When it is on, the label does **not** keep a test cluster. Once the cleaner has decided to delete a cluster, it removes the label right before deleting from:

- the Cluster, and the objects its `spec.infrastructureRef` and `spec.controlPlaneRef` point to,
- the App or HelmRelease,
- the HelmRelease's OCIRepository, and the ResourceSet and ResourceSetInputProviders that render it, which it also deletes,
- the cluster's ConfigMaps (label `giantswarm.io/cluster`).

An infrastructure or control plane object of a kind the cleaner may not read keeps its label: the cleaner logs it and deletes the cluster as before. Its ClusterRole covers the kinds the Giant Swarm cluster charts label.

To keep a cluster, use the `keep-until` label or the `alpha.giantswarm.io/ignore-cluster-deletion` annotation.

The chart grants the permissions to remove the label, and to read and delete ResourceSets, only when the switch is on.

When it is off, or for a cluster in the `org-giantswarm` namespace, the cleaner never removes the label. It then skips a cluster whose Cluster or release carries the label, because deleting the release would start an uninstall that Kyverno stops half way, and it leaves a labelled OCIRepository and labelled ConfigMaps out of the delete. With the switch off it neither reads nor deletes ResourceSets, and does not read infrastructure or control plane objects, as before the switch existed.

## What is never touched

The cleaner removes no label, and deletes nothing, for:

- clusters in the `org-giantswarm` namespace that carry the label: the management cluster's own Cluster lives there,
- clusters with `keep-until` (through the given day) or the ignore annotation,
- clusters older than 7 days without `keep-until`,
- clusters with a GitOps-managed (Flux label `kustomize.toolkit.fluxcd.io/name`) Cluster, App or HelmRelease, or, with the switch on, infrastructure or control plane object,
- clusters whose release someone else is deleting,
- suspended HelmReleases: deleting one skips the Helm uninstall and would leave the cluster running,
- HelmReleases a ResourceSet renders: flux-operator would render them again, and the cluster with them,
- anything in dry run.

When deleting a cluster, it also keeps:

- GitOps-managed ConfigMaps, OCIRepositories, ResourceSets and ResourceSetInputProviders,
- an OCIRepository outside the cluster's namespace, or one another HelmRelease references,
- a ResourceSet whose inventory lists anything besides the OCIRepository, or does not list it (for example before its first successful reconcile), or that another ResourceSet renders, and with it the OCIRepository,
- a ResourceSetInputProvider another ResourceSet may read (by name, selector or `dependsOn`).

## Finishing a deletion

Right before deleting a cluster's release, the cleaner sets the `cluster-cleaner.giantswarm.io/deleting` annotation on the release (only with the switch on, and outside `org-giantswarm`). Right after, it sets the `cluster-cleaner.giantswarm.io/deleted-at` annotation on the Cluster, and records the release's OCIRepository in `cluster-cleaner.giantswarm.io/oci-repository`. The Cluster annotation always means the cleaner deleted the release. If setting it fails, or the pod restarts in between, the next pass, also once the Cluster is deleting, finds the deleting release with the cleaner's annotation and marks the Cluster then, with the release's time, unless the Cluster got `keep-until`, the ignore annotation or the Flux label in the meantime. A release counts as the cleaner's only if it started deleting within 10 minutes of that annotation, either way to allow for clock skew between the pod and the API server, so one whose delete failed is not adopted when someone else deletes it later. Each attempt sets the annotation's time again. Once the release is gone, a failed mark can no longer be recovered. Every pass outside dry run reads the Cluster from the API server, and decides on the release, its OCIRepository and what else references it as the API server has them, not the cache, so a keep rule or mark the cache has not seen yet counts, and the cleaner never deletes a release twice. Dry run reads the Cluster and the release from the cache, and the OCIRepository and what else references it from the API server; with the switch on and outside `org-giantswarm`, it also reads the ResourceSet, its providers, the other ResourceSets, the infrastructure and control plane objects and the ConfigMaps from the API server.

Until the Cluster is gone, every minute once the Cluster is deleting (every 5 minutes before that), the cleaner then:

- removes the label again from the Cluster's infrastructure and control plane objects,
- retries deleting the OCIRepository with its ResourceSet and providers, and the ConfigMaps,
- deletes the Cluster itself if the uninstall finished but left it, for example because something put its label back.

It does all of this only while the release is deleting or after it is gone, never while it is live, suspended, GitOps-managed or rendered by a ResourceSet; once the Cluster is deleting, it then checks again hourly.

It deletes a ResourceSet's providers before the ResourceSet, so a failure leaves something to retry from. It does nothing while an infrastructure or control plane object is GitOps-managed, and checks again hourly once the Cluster is deleting, every 5 minutes before that. A failed step is logged and, in most cases, tried again on a later pass. Some failures stop the pass and others do not, but none lets the cleaner delete what it would otherwise keep. It deletes the leftover Cluster CR only once the API server, not the cache, shows the release gone and every other leftover was retried. It stops as soon as the cluster gets `keep-until`, the ignore annotation or the Flux label, and 7 days after the mark, whether or not the Cluster is deleting yet.

Leftovers are only retried while the Cluster exists, as the cleaner adds no finalizer to it: an OCIRepository, ResourceSet, provider or ConfigMap whose delete still fails when the Cluster is gone stays, and may already have lost its label, since the cleaner removes it before the delete (for an OCIRepository a ResourceSet renders, before deleting the ResourceSet). With the switch off, the cleaner does not annotate the release, so if marking the Cluster fails it does not recognise the deletion as its own; there are no labels to remove then, only unlabelled leftovers.

If a step fails after the labels are removed, the cluster can be left without its labels and not deleted; the next reconcile continues, unless someone keeps the cluster in between. Add the label back to protect it outside the cleaner.

## Audit

- Each removal is a `PreventDeletionLabelRemoved` event on the Cluster, a log line, and a count in the `prevent_deletion_cleared_total` metric. A label already gone on the server is not counted. Kubernetes may merge many similar events into one; the logs and metric keep each.
- `deletion_succeeded_total` counts each delete of a cluster's release by the cleaner, so once per cluster unless someone recreates the release; a delete that fails on the client but succeeds on the server is not counted. `deletion_ignored_total` does not count a cluster the cleaner marked, whatever keeps it afterwards. `deletion_pending_total` counts the times a deleting cluster was reconciled that the cleaner has not marked as its own: one someone else deleted, one the cleaner deleted whose failed mark it could not recover (switch off, the `org-giantswarm` namespace, a Cluster or release to be kept now, a deletion more than 10 minutes from the release's annotation, or a release already gone), a vintage cluster, or any deleting cluster in dry run. A marked cluster the cleaner stops finishing is not counted.
- The `ClusterMarkedForDeletion` warning an hour before the deletion says that the label does not keep the cluster.
- In dry run, the cleaner logs each label a real run would remove (`DryRun: would remove label …`), each ResourceSet and ResourceSetInputProvider it would delete (`DryRun: would delete …`), and each cluster it would skip for a label it may not remove or a release someone else is deleting (`DryRun: would skip the cluster …`). Clusters kept for other reasons are logged as in a real run. Dry run does not report what the cleaner would retry for a deletion a real run started, such as deleting a Cluster CR the uninstall left.
