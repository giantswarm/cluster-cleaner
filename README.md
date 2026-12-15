[![CircleCI](https://circleci.com/gh/giantswarm/cluster-cleaner.svg?style=shield)](https://circleci.com/gh/giantswarm/cluster-cleaner)

# cluster-cleaner

This operator is intended to automate deletion of giant swarm workload test clusters. By default your cluster will be deleted after default TTL is reached (4 hours).

## how to prevent cluster from being deleted

To prevent your cluster from being deleted you can set one of two annotations.

1. Your cluster wont' be deleted until you remove the annotation:

```
annotations:
  alpha.giantswarm.io/ignore-cluster-deletion: "true"
```

2. Your cluster will be deleted after the date you've set expired.

```
labels:
	keep-until: "2022-02-01"
```

Clusters managed through GitOps (Flux `kustomize.toolkit.fluxcd.io/name` label) are never deleted, and neither are clusters older than 7 days without `keep-until`.

The `giantswarm.io/prevent-deletion` label does not keep a test cluster on installations that turn on `clusterCleaner.clearPreventDeletion`: see [docs/prevent-deletion.md](docs/prevent-deletion.md).

## observability

The operator exposes a couple of prometheus metrics.

- `deletion_ignored_total`: the number of all ignored cluster deletion. A cluster the cleaner marked with `cluster-cleaner.giantswarm.io/deleted-at` is not counted here again, whatever keeps it afterwards; the logs say why it stays.
- `deletion_pending_total`: the number of times a deleting cluster was reconciled that the cleaner has not marked as its own: one someone else deleted, one the cleaner deleted whose failed mark it could not recover (switch off, the `org-giantswarm` namespace, a Cluster or release to be kept now, a deletion more than 10 minutes from the release's annotation, or a release already gone), a vintage cluster, or any deleting cluster in dry run. A marked cluster the cleaner stops finishing is not counted.
- `deletion_errors_total`: the number of errors while deleting clusters, including each failed retry of what a deletion left behind.
- `deletion_succeeded_total`: the number of clusters whose deletion the cleaner started successfully, counted at most once per cluster, also when its release comes back and the cleaner deletes it again. A release delete that fails on the client but succeeds on the server is not counted.
- `prevent_deletion_cleared_total`: the number of `giantswarm.io/prevent-deletion` labels removed before a deletion.

## flow diagram ([edit link](https://drive.google.com/file/d/1UBiuc4DHwg5JS_K9Y0uDwL4sVX5wCcb2/view?usp=sharing))

![](https://user-images.githubusercontent.com/5674762/238959954-7e242d3c-bc20-40ec-b564-3daa27a932e2.png)
