package controllers

import (
	"time"

	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	ignoreClusterDeletion = "alpha.giantswarm.io/ignore-cluster-deletion"
	keepUntil             = "keep-until"

	// defaultTTL is the default time to live for a cluster.
	defaultTTL = 4 * time.Hour

	// eventDefaultTTL is the default time when we sent a `ClusterMarkedForDeletion` event.
	eventDefaultTTL = defaultTTL - 1*time.Hour

	// keepUntilTimeLayout is the layout for the `keep-until` label.
	keepUntilTimeLayout = "2006-01-02"

	// helmReleaseNameAnnotation is the annotation containing the chart release name
	helmReleaseNameAnnotation = "meta.helm.sh/release-name"

	// helmReleaseNamespaceAnnotation is the annotation containing the chart release namespace
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"

	// fluxHelmReleaseNameLabel and fluxHelmReleaseNamespaceLabel are set by Flux's helm-controller on
	// every object it renders, pointing at the owning HelmRelease. They're needed because the Helm
	// release name/namespace annotations don't match the HelmRelease's own name/namespace when it
	// sets spec.targetNamespace or spec.releaseName.
	fluxHelmReleaseNameLabel      = "helm.toolkit.fluxcd.io/name"
	fluxHelmReleaseNamespaceLabel = "helm.toolkit.fluxcd.io/namespace"

	// fluxLabel is the label for checking if the cluster is created via git-ops
	fluxLabel = "kustomize.toolkit.fluxcd.io/name"

	clusterOperatorVersion = "cluster-operator.giantswarm.io/version"
)

func requeue() reconcile.Result {
	return ctrl.Result{
		RequeueAfter: time.Minute * 5,
	}
}

// finishRequeue is how soon a deletion the cleaner started is checked again: soon, as
// its leftovers can only be retried while the Cluster CR exists.
func finishRequeue() reconcile.Result {
	return ctrl.Result{
		RequeueAfter: time.Minute,
	}
}

func getClusterCreationTimeStamp(cluster *capi.Cluster) time.Time {
	return cluster.CreationTimestamp.UTC()
}

func deletionTimeReached(cluster *capi.Cluster) bool {
	return time.Now().UTC().After(getClusterCreationTimeStamp(cluster).Add(defaultTTL))
}

func deletionTime(cluster *capi.Cluster) int {
	return int(defaultTTL.Minutes()) - int(time.Now().UTC().Sub(getClusterCreationTimeStamp(cluster)).Minutes())
}

func deletionEventTimeReached(cluster *capi.Cluster) bool {
	return time.Now().UTC().After(getClusterCreationTimeStamp(cluster).Add(eventDefaultTTL))
}

func hasChartAnnotations(cluster *capi.Cluster) bool {
	releaseName, nameOK := cluster.Annotations[helmReleaseNameAnnotation]
	releaseNamespace, namespaceOK := cluster.Annotations[helmReleaseNamespaceAnnotation]
	return nameOK && namespaceOK && releaseName != "" && releaseNamespace != ""
}

func hasHelmReleaseLabels(cluster *capi.Cluster) bool {
	return cluster.Labels[fluxHelmReleaseNameLabel] != "" && cluster.Labels[fluxHelmReleaseNamespaceLabel] != ""
}

func getClusterAppNamespacedName(cluster *capi.Cluster) client.ObjectKey {
	return client.ObjectKey{
		Name:      cluster.Annotations[helmReleaseNameAnnotation],
		Namespace: cluster.Annotations[helmReleaseNamespaceAnnotation],
	}
}

// getClusterHelmReleaseNamespacedName returns the HelmRelease that rendered the cluster,
// preferring the Flux origin labels and falling back to the Helm release annotations.
func getClusterHelmReleaseNamespacedName(cluster *capi.Cluster) client.ObjectKey {
	if hasHelmReleaseLabels(cluster) {
		return client.ObjectKey{
			Name:      cluster.Labels[fluxHelmReleaseNameLabel],
			Namespace: cluster.Labels[fluxHelmReleaseNamespaceLabel],
		}
	}
	return getClusterAppNamespacedName(cluster)
}
