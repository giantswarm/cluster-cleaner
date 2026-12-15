/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	gsapplication "github.com/giantswarm/apiextensions-application/api/v1alpha1"
	"github.com/giantswarm/k8smetadata/pkg/label"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/tools/record"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// ClusterReconciler reconciles a Cluster object
type ClusterReconciler struct {
	ctrlclient.Client
	Log    logr.Logger
	Scheme *runtime.Scheme
	DryRun bool

	// APIReader reads from the API server directly, for lists the cache should not hold,
	// such as every ConfigMap on the management cluster. Falls back to Client when nil.
	APIReader ctrlclient.Reader

	// ClearPreventDeletion lets the cleaner remove the giantswarm.io/prevent-deletion
	// label from a cluster's resources right before deleting them.
	ClearPreventDeletion bool

	recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters/finalizers,verbs=update
// The chart grants patch on HelmReleases and OCIRepositories, and the infrastructure,
// control plane and flux-operator rules below, only with clusterCleaner.clearPreventDeletion.
// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=awsclusters;awsmanagedclusters;azureasomanagedclusters;azureasomanagedcontrolplanes;azureclusters;vcdclusters;vsphereclusters,verbs=get;patch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=awsmanagedcontrolplanes;kubeadmcontrolplanes,verbs=get;patch
// +kubebuilder:rbac:groups=fluxcd.controlplane.io,resources=resourcesets,verbs=get;list;patch;delete
// +kubebuilder:rbac:groups=fluxcd.controlplane.io,resources=resourcesetinputproviders,verbs=get;patch;delete

func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("cluster", req.NamespacedName)

	// Fetch the Cluster instance.
	cluster := &capi.Cluster{}
	if err := r.Get(ctx, req.NamespacedName, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, err
	}
	// a pass that may act decides on the API server's copy: the cache may not have seen
	// a keep rule, a mark or a deletion yet
	if !r.DryRun {
		server := &capi.Cluster{}
		if err := r.reader().Get(ctx, req.NamespacedName, server); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			// not counted: it is not about deleting this cluster, and controller-runtime
			// counts failed reconciles itself
			log.Error(err, "unable to get cluster from the API server")
			return ctrl.Result{}, errors.Wrap(err, "unable to get cluster")
		}
		cluster = server
	}

	return r.reconcile(ctx, cluster, log)
}

// reader reads from the API server, or from the client when no APIReader is set.
func (r *ClusterReconciler) reader() ctrlclient.Reader {
	if r.APIReader == nil {
		return r.Client
	}
	return r.APIReader
}

func (r *ClusterReconciler) reconcile(ctx context.Context, cluster *capi.Cluster, log logr.Logger) (ctrl.Result, error) {
	// ignore cluster deletion if timestamp is not nil or zero
	if !cluster.DeletionTimestamp.IsZero() {
		// a cluster the cleaner started deleting: finish what the first pass may have left,
		// without counting it as pending again on every pass
		if !r.DryRun && !markedByCleaner(cluster) {
			if err := recoverMark(ctx, log, r.Client, r.clearer(cluster), cluster); err != nil {
				log.Error(err, "unable to check whether cluster-cleaner deleted the cluster's release")
				ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
				return ctrl.Result{}, err
			}
		}
		if markedByCleaner(cluster) && !r.DryRun {
			if reason := finishKeepReason(cluster); reason != "" {
				log.Info(fmt.Sprintf("%s. Cluster-cleaner will not finish deleting it", reason))
				return ctrl.Result{}, nil
			}
			// nothing changes by itself while something must be kept: check hourly
			switch finishClusterDeletion(ctx, log, r.Client, r.clearer(cluster), cluster) {
			case finishKept, finishWaiting:
				return ctrl.Result{RequeueAfter: time.Hour}, nil
			default:
				return finishRequeue(), nil
			}
		}
		PendingTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info("Deletion for cluster is already applied")
		return ctrl.Result{}, nil
	}

	// ignore GitOps-managed resources
	if _, ok := cluster.Labels[fluxLabel]; ok {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("Found label %s. Cluster will be ignored for deletion", fluxLabel))
		return ctrl.Result{}, nil
	}

	// ignore cluster from being deleted if ignore annotation is set
	if _, ok := cluster.Annotations[ignoreClusterDeletion]; ok {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("Found annotation %s. Cluster will be ignored for deletion", ignoreClusterDeletion))
		return ctrl.Result{}, nil
	}

	// check if cluster has a keep-until label with a valid ISO date string
	if v, ok := cluster.Labels[keepUntil]; ok {
		t, err := time.Parse(keepUntilTimeLayout, v)
		if err != nil {
			ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
			log.Error(err, "failed to parse keep-until label value for cluster")
			return ctrl.Result{}, nil
		}
		if time.Now().UTC().Before(t.AddDate(0, 0, 1)) {
			IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
			log.Info(fmt.Sprintf("Found label %s. Cluster will be ignored for deletion", keepUntil))
			return ctrl.Result{RequeueAfter: 24 * time.Hour}, nil
		}
	} else {
		// ignore cluster from being deleted if it is older than 7 days and do NOT have keep-until label
		// this is to prevent deletion in a case of accidental deployment of the app to production MCs
		if time.Since(cluster.CreationTimestamp.Time).Hours() > 24*7 {
			log.Info(fmt.Sprintf("Cluster is older than 7 days and does not have label %s. Cluster will be ignored for deletion", keepUntil))
			return ctrl.Result{}, nil
		}

	}

	// immediately delete the cluster if defaultTTL has passed
	if deletionTimeReached(cluster) {
		if !r.DryRun {
			// if it's a vintage cluster, we just try to remove the Cluster CR
			if _, ok := cluster.Labels[clusterOperatorVersion]; ok {
				err := deleteVintageCluster(ctx, log, r.Client, r.clearer(cluster), cluster)
				if err != nil {
					return ctrl.Result{}, err
				}
			} else {
				deleting, err := deleteClusterApp(ctx, log, r.Client, r.clearer(cluster), cluster)
				if err != nil {
					return ctrl.Result{}, err
				}
				// check again until the uninstall has deleted the Cluster CR
				if deleting {
					return requeue(), nil
				}
			}
		} else {
			log.Info("DryRun: skipping sending deletion event for cluster")
			r.logDryRunClears(ctx, log, cluster)
		}

		return ctrl.Result{}, nil
	}

	// only send marked for deletion event if we still have ~1h before the cluster gets deleted
	if deletionEventTimeReached(cluster) {
		if !r.DryRun {
			log.Info("Cluster is marked for deletion")
			r.submitClusterDeletionEvent(cluster, r.deletionWarning(cluster))
		} else {
			log.Info("DryRun: skipping sending deletion event for cluster")
		}
		return ctrl.Result{
			RequeueAfter: 1 * time.Hour,
		}, nil
	}

	return requeue(), nil
}

func deleteVintageCluster(ctx context.Context, log logr.Logger, client ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) error {
	if reason := pd.keepReason(cluster, "", nil); reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return nil
	}
	// before the first label is removed: a rule the cache has not seen keeps the labels
	reason, err := pd.clusterKeptNow(ctx, cluster)
	if err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	if reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return nil
	}
	log.Info("Cluster is being deleted")
	keep, err := pd.clearClusterObjects(ctx, log, client, cluster)
	if err != nil {
		log.Error(err, "unable to remove the prevent-deletion label from the cluster's objects")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	if keep {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return nil
	}
	// a keep rule added since: read it again, and delete only while nothing changes
	server, reason, err := pd.clusterBeforeDelete(ctx, cluster)
	if err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	if server == nil {
		return nil
	}
	if reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return nil
	}
	if err := deleteUnchanged(ctx, client, server); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		if apierrors.IsConflict(err) {
			log.Info("Cluster changed since it was read. It will be checked again")
			return err
		}
		log.Error(err, "unable to delete cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	log.Info("Cluster was deleted")
	SuccessTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
	return nil
}

// deleteClusterApp tears down the release that provisions the cluster's workload,
// whether it's still App-operator managed (App CR) or has moved to being managed
// directly by Flux (HelmRelease). The App CR is looked up by the Helm release
// name/namespace annotations; the HelmRelease by the Flux origin labels, falling
// back to the annotations.
// TODO(cluster-cleaner): once every cluster has migrated off App CRs, drop the App path.
func deleteClusterApp(ctx context.Context, log logr.Logger, client ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) (bool, error) {
	// CAPI-based cluster but without Helm annotation? weird! should not happen; if do, we have log it
	if !hasChartAnnotations(cluster) && !hasHelmReleaseLabels(cluster) {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info("Chart annotation not found for CAPI-based cluster. Cluster will be ignored for deletion")
		return false, nil
	}

	// a deletion the cleaner started: stop retrying it 7 days after the mark
	if markedByCleaner(cluster) {
		if reason := finishKeepReason(cluster); reason != "" {
			log.Info(fmt.Sprintf("%s. Cluster-cleaner will not finish deleting it", reason))
			return false, nil
		}
	}
	kind, release, err := lookupRelease(ctx, client, cluster)
	if err != nil {
		log.Error(err, "Unable to get release for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		// returned, so controller-runtime retries with backoff
		return false, err
	}
	result := releaseGone
	if release != nil {
		result, release, err = deleteRelease(ctx, log, client, pd, cluster, kind, release)
		if err != nil {
			return false, err
		}
	}
	switch result {
	case releaseIgnored:
		return false, nil
	case releaseWaiting:
		return true, nil
	case releaseGone:
		if !markedByCleaner(cluster) {
			IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
			log.Info("No App or HelmRelease found for cluster. Cluster will be ignored for deletion")
			return false, nil
		}
		// the uninstall of the release the cleaner deleted is done, but left the Cluster
		// CR, for example because its label was put back: delete it directly
		return true, deleteLeftoverCluster(ctx, log, client, pd, cluster)
	case releaseDeleted:
		SuccessTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
	}

	// also after an earlier reconcile deleted the release: retry what it may have left
	if key, ok := chartRefKey(release); ok {
		deleteChartRefOCIRepository(ctx, log, client, pd, cluster, ctrlclient.ObjectKeyFromObject(release), key)
	}
	if err := deleteClusterConfigMaps(ctx, log, client, pd, cluster); err != nil {
		return true, err
	}
	if result == releaseDeleted {
		log.Info("Cluster apps and configmaps were deleted")
	}
	return true, nil
}

// recoverMark marks a Cluster whose release the cleaner deleted when marking it failed
// or the pod restarted right after the delete: the release, as the API server has it,
// is deleting and carries the cleaner's annotation from right before. cluster must be
// the API server's copy; the mark patch updates it.
func recoverMark(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) error {
	if !pd.on() || (!hasChartAnnotations(cluster) && !hasHelmReleaseLabels(cluster)) {
		return nil
	}
	_, release, err := lookupRelease(ctx, pd.reader, cluster)
	if err != nil || release == nil || releaseKeepReason(release) != "" {
		return err
	}
	at, ok := ownDeletion(release)
	if !ok {
		return nil
	}
	// a cluster that is to be kept now gets no mark, so nothing finishes deleting it
	if reason := clusterKeepReason(cluster); reason != "" {
		log.Info(fmt.Sprintf("%s. The cleaner deleted the release, but will not mark the cluster", reason))
		return nil
	}
	log.Info("The cleaner deleted the release but did not mark the cluster. Marking it now")
	return markDeletedByCleaner(ctx, c, cluster, release, at)
}

// deleteLeftoverCluster deletes the Cluster CR whose release the cleaner deleted and
// whose uninstall is done, after removing the label from it and its referenced objects,
// and retries the release's other leftovers.
func deleteLeftoverCluster(ctx context.Context, log logr.Logger, client ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) error {
	// the cache may not have seen a release that exists
	_, release, err := lookupRelease(ctx, pd.reader, cluster)
	if err != nil {
		log.Error(err, "Unable to get release for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	if release != nil {
		log.Info(fmt.Sprintf("%s/%s still exists. The Cluster CR stays", release.GetNamespace(), release.GetName()))
		return nil
	}
	// before the first label is removed: a rule the cache has not seen keeps the labels
	if reason, err := pd.clusterKeptNow(ctx, cluster); err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	} else if reason != "" {
		log.Info(fmt.Sprintf("%s. The Cluster CR the uninstall left stays", reason))
		return nil
	}
	// only once every leftover was retried and the release is still gone
	if finishClusterDeletion(ctx, log, client, pd, cluster) != finishDone {
		return nil
	}
	if reason := pd.keepReason(cluster, "", nil); reason != "" {
		log.Info(fmt.Sprintf("%s. The Cluster CR the uninstall left stays", reason))
		return nil
	}
	if err := pd.clear(ctx, log, client, clusterKind, cluster); err != nil {
		log.Error(err, "unable to remove the prevent-deletion label from the cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	// a keep rule added since the start of the pass: read it again, and delete only
	// while nothing changes
	server, reason, err := pd.clusterBeforeDelete(ctx, cluster)
	if err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	if server == nil {
		return nil
	}
	if reason != "" {
		log.Info(fmt.Sprintf("%s. The Cluster CR the uninstall left stays", reason))
		return nil
	}
	log.Info("The release is gone but the Cluster CR is not. Cluster is being deleted")
	if err := deleteUnchanged(ctx, client, server); err != nil && !apierrors.IsNotFound(err) {
		if apierrors.IsConflict(err) {
			log.Info("Cluster changed since it was read. It will be checked again")
			return nil
		}
		log.Error(err, "unable to delete cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	return nil
}

// finishClusterDeletion runs, on every reconcile until the Cluster CR is gone, the steps
// a cleaner-started deletion may not have completed: the prevent-deletion label on the
// Cluster's infrastructure and control plane objects, the chart's OCIRepository (the
// one the HelmRelease references, or once it is gone, the one recorded on the Cluster),
// and the cluster's ConfigMaps. It touches nothing while the release exists and is not
// being deleted, or is suspended, GitOps-managed or rendered by a ResourceSet, and
// nothing when an infrastructure or control plane object is GitOps-managed. After a
// failed read or label removal it touches nothing more. Failures are logged and
// retried on the next reconcile.
func finishClusterDeletion(ctx context.Context, log logr.Logger, client ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) finishResult {
	hasRelease := hasChartAnnotations(cluster) || hasHelmReleaseLabels(cluster)
	var release ctrlclient.Object
	if hasRelease {
		// from the API server: never act on a cache that has not seen a live release
		var err error
		_, release, err = lookupRelease(ctx, pd.reader, cluster)
		if err != nil {
			log.Error(err, "Unable to get release for cluster")
			ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
			return finishFailed
		}
		// never touch the objects of a release that is not being deleted, or must be kept
		if release != nil && release.GetDeletionTimestamp().IsZero() {
			log.Info(fmt.Sprintf("%s/%s is not being deleted. The cluster's objects will be kept", release.GetNamespace(), release.GetName()))
			return finishKept
		}
		if release != nil {
			if reason := releaseKeepReason(release); reason != "" {
				log.Info(fmt.Sprintf("%s/%s: %s. The cluster's objects will be kept", release.GetNamespace(), release.GetName(), reason))
				return finishKept
			}
		}
	}
	keep, err := pd.clearClusterObjects(ctx, log, client, cluster)
	if err != nil {
		// a failed read may hide a GitOps-managed object: touch nothing else
		log.Error(err, "unable to remove the prevent-deletion label from the cluster's objects")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return finishFailed
	}
	if keep {
		return finishWaiting
	}
	if hasRelease {
		if release != nil {
			if key, ok := chartRefKey(release); ok {
				deleteChartRefOCIRepository(ctx, log, client, pd, cluster, ctrlclient.ObjectKeyFromObject(release), key)
			}
		} else if key, ok := recordedOCIRepository(cluster); ok {
			deleteChartRefOCIRepository(ctx, log, client, pd, cluster, getClusterHelmReleaseNamespacedName(cluster), key)
		}
	}
	_ = deleteClusterConfigMaps(ctx, log, client, pd, cluster)
	if release != nil {
		return finishDeleting
	}
	return finishDone
}

// deleteClusterConfigMaps deletes the cluster's ConfigMaps, leaving GitOps-managed ones
// and, while the cleaner may not remove the prevent-deletion label, labelled ones alone.
func deleteClusterConfigMaps(ctx context.Context, log logr.Logger, client ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster) error {
	cmSelector := clusterConfigMapSelector(cluster)
	if !pd.on() {
		unlabelled, _ := labels.NewRequirement(label.PreventDeletion, selection.DoesNotExist, nil)
		cmSelector = cmSelector.Add(*unlabelled)
	}
	if err := clearConfigMapsPreventDeletion(ctx, log, client, pd, cluster, cmSelector); err != nil {
		log.Error(err, "unable to remove the prevent-deletion label from the cluster's ConfigMaps")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	propagationPolicy := metav1.DeletePropagationBackground
	if err := client.DeleteAllOf(ctx, &corev1.ConfigMap{}, &ctrlclient.DeleteAllOfOptions{
		ListOptions: ctrlclient.ListOptions{
			Namespace:     cluster.GetNamespace(),
			LabelSelector: cmSelector,
		},
		DeleteOptions: ctrlclient.DeleteOptions{
			PropagationPolicy: &propagationPolicy,
		},
	}); err != nil {
		log.Error(err, "unable to delete ConfigMaps for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	return nil
}

// clusterConfigMapSelector selects the cluster's ConfigMaps, leaving GitOps-managed ones out.
func clusterConfigMapSelector(cluster *capi.Cluster) labels.Selector {
	byCluster, _ := labels.NewRequirement(label.Cluster, selection.In, []string{cluster.Name})
	notGitOps, _ := labels.NewRequirement(fluxLabel, selection.DoesNotExist, nil)
	return labels.NewSelector().Add(*byCluster, *notGitOps)
}

// lookupRelease finds the release CR that provisions the cluster: the App CR named by
// the Helm release annotations, unless the cluster carries the Flux origin labels,
// and otherwise, or when there is no such App CR, the HelmRelease. It returns a nil
// object when neither exists.
func lookupRelease(ctx context.Context, c ctrlclient.Reader, cluster *capi.Cluster) (string, ctrlclient.Object, error) {
	if hasChartAnnotations(cluster) && !hasHelmReleaseLabels(cluster) {
		app := &gsapplication.App{}
		err := c.Get(ctx, getClusterAppNamespacedName(cluster), app)
		if err == nil {
			return "App", app, nil
		}
		if !apierrors.IsNotFound(err) {
			return "", nil, errors.Wrap(err, "unable to get App")
		}
	}

	// no App CR - the cluster's release may be managed by a Flux HelmRelease instead
	hr := &helmv2.HelmRelease{}
	if err := c.Get(ctx, getClusterHelmReleaseNamespacedName(cluster), hr); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, nil
		}
		return "", nil, errors.Wrap(err, "unable to get HelmRelease")
	}
	return "HelmRelease", hr, nil
}

// releaseResult is the outcome of trying to delete a cluster's release CR.
type releaseResult int

const (
	releaseIgnored  releaseResult = iota // CR must be kept, or someone else is deleting it
	releaseErrored                       // already logged and counted; caller should stop
	releaseDeleting                      // CR was already being deleted by an earlier reconcile
	releaseDeleted                       // CR was deleted by this reconcile
	releaseGone                          // CR does not exist on the server
	releaseWaiting                       // the cleaner's own deletion, waiting on a GitOps-managed object
)

// finishResult says how far finishClusterDeletion got.
type finishResult int

const (
	finishDone     finishResult = iota // retried every leftover, and the release is gone
	finishDeleting                     // retried every leftover while the release is still deleting
	finishFailed                       // stopped at a failed read or label removal; retry soon
	finishKept                         // touched nothing: the release is live or must be kept
	finishWaiting                      // touched nothing: an infrastructure or control plane object is GitOps-managed
)

// releaseKeepReason says why the release must be left alone, or "" when it may be deleted.
func releaseKeepReason(obj ctrlclient.Object) string {
	// ignore GitOps-managed resources, ensure we're not deleting the MC's own release
	if _, ok := obj.GetLabels()[fluxLabel]; ok {
		return fmt.Sprintf("Found label %s", fluxLabel)
	}
	// helm-controller deletes a suspended HelmRelease without a Helm uninstall, which
	// would leave the cluster running without anything managing it
	if hr, ok := obj.(*helmv2.HelmRelease); ok && hr.Spec.Suspend {
		return "It is suspended, so deleting it would not uninstall the cluster"
	}
	// flux-operator would render it again, and with it the cluster
	if rs := obj.GetLabels()[resourceSetNameLabel]; rs != "" {
		return fmt.Sprintf("It is rendered by ResourceSet %s, which would render it again", rs)
	}
	return ""
}

// deleteRelease deletes the cluster's release CR, unless it must be kept. The same
// rules apply regardless of kind.
//
// It decides on the release as the API server has it, and on the cluster as the caller
// read it from the API server, not the cache,
// so it neither deletes nor counts a release twice, and it returns the release as read.
func deleteRelease(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster, kind string, cached ctrlclient.Object) (releaseResult, ctrlclient.Object, error) {
	obj, err := pd.fresh(ctx, cached)
	if err != nil {
		log.Error(err, fmt.Sprintf("unable to get %s for cluster", kind))
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, cached, err
	}
	if obj == nil {
		return releaseGone, cached, nil
	}

	// the cleaner's own deletion was counted when it deleted the release: never again
	counted := markedByCleaner(cluster)
	if reason := releaseKeepReason(obj); reason != "" {
		if !counted {
			IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		}
		log.Info(fmt.Sprintf("%s %s/%s: %s. Cluster will be ignored for deletion", kind, obj.GetNamespace(), obj.GetName(), reason))
		return releaseIgnored, obj, nil
	}
	// with the label in place and no permission to remove it, deleting the release would
	// start an uninstall that Kyverno stops half way
	if reason := pd.keepReason(cluster, kind, obj); reason != "" {
		if !counted {
			IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		}
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return releaseIgnored, obj, nil
	}

	// a release being deleted: by an earlier reconcile, whose leftovers the caller
	// retries, or by someone else, whose cluster the cleaner leaves alone
	if !obj.GetDeletionTimestamp().IsZero() {
		marked := markedByCleaner(cluster)
		// the cleaner annotated the release right before deleting it: marking the Cluster
		// failed, or the pod restarted, after the delete
		if at, ok := ownDeletion(obj); !marked && ok {
			if reason := clusterKeepReason(cluster); reason != "" {
				log.Info(fmt.Sprintf("%s. The cleaner deleted the release, but will not mark the cluster", reason))
				return releaseIgnored, obj, nil
			}
			log.Info("The cleaner deleted the release but did not mark the cluster. Marking it now")
			if err := markDeletedByCleaner(ctx, c, cluster, obj, at); err != nil {
				log.Error(err, "unable to mark the cluster as deleted by cluster-cleaner")
				ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
				return releaseErrored, obj, err
			}
			// the recovered mark keeps the time of the attempt, which may be past the deadline
			if reason := finishKeepReason(cluster); reason != "" {
				log.Info(fmt.Sprintf("%s. Cluster-cleaner will not finish deleting it", reason))
				return releaseIgnored, obj, nil
			}
			marked = true
		}
		if !marked {
			IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
			log.Info(fmt.Sprintf("%s %s/%s is being deleted by someone else. Cluster will be ignored for deletion", kind, obj.GetNamespace(), obj.GetName()))
			return releaseIgnored, obj, nil
		}
		log.Info(fmt.Sprintf("%s %s/%s is already being deleted", kind, obj.GetNamespace(), obj.GetName()))
	}

	// before the first label is removed: a rule the cache has not seen keeps the labels
	if reason, err := pd.clusterKeptNow(ctx, cluster); err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	} else if reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return releaseIgnored, obj, nil
	}

	// Deleting the release uninstalls the chart, which deletes the Cluster CR it renders,
	// and CAPI then deletes the infrastructure and control plane objects: all must lose
	// the prevent-deletion label first, or Kyverno refuses the deletes.
	keep, err := pd.clearClusterObjects(ctx, log, c, cluster)
	if err != nil {
		log.Error(err, "unable to remove the prevent-deletion label from the cluster's objects")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	}
	if keep {
		// the cleaner's own deletion is counted already: wait for the object to change
		if !obj.GetDeletionTimestamp().IsZero() {
			return releaseWaiting, obj, nil
		}
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseIgnored, obj, nil
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return releaseDeleting, obj, nil
	}

	log.Info(fmt.Sprintf("Cluster has exceeded the default time to live (%s) and will be deleted", defaultTTL))

	if err := pd.clear(ctx, log, c, kind, obj); err != nil {
		log.Error(err, fmt.Sprintf("unable to remove the prevent-deletion label from %s", kind))
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	}
	// annotate the release too, so a later pass recognises the deletion as the cleaner's
	// even if marking the Cluster below fails; only a release that is deleting counts
	if err := pd.annotateRelease(ctx, c, kind, obj); err != nil {
		log.Error(err, fmt.Sprintf("unable to annotate %s", kind))
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	}

	// a keep rule added since the reads above, on the release or on the cluster: read both
	// again, and delete the release only while it does not change
	latest, err := pd.fresh(ctx, obj)
	if err != nil {
		log.Error(err, fmt.Sprintf("unable to get %s for cluster", kind))
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	}
	if latest == nil {
		return releaseGone, obj, nil
	}
	obj = latest
	if reason := releaseKeepReason(obj); reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s %s/%s: %s. Cluster will be ignored for deletion", kind, obj.GetNamespace(), obj.GetName(), reason))
		return releaseIgnored, obj, nil
	}
	if reason := pd.keepReason(nil, kind, obj); reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return releaseIgnored, obj, nil
	}
	// the release was not deleting at the first read: someone else is deleting it now
	if !obj.GetDeletionTimestamp().IsZero() {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s %s/%s is being deleted by someone else. Cluster will be ignored for deletion", kind, obj.GetNamespace(), obj.GetName()))
		return releaseIgnored, obj, nil
	}
	server, reason, err := pd.clusterBeforeDelete(ctx, cluster)
	if err != nil {
		log.Error(err, "unable to get cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return releaseErrored, obj, err
	}
	if server != nil && reason != "" {
		IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		log.Info(fmt.Sprintf("%s. Cluster will be ignored for deletion", reason))
		return releaseIgnored, obj, nil
	}

	if err := deleteReleaseObj(ctx, log, c, cluster, kind, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return releaseGone, obj, nil
		}
		if apierrors.IsConflict(err) {
			// changed since it was read: check it again on the next pass
			return releaseWaiting, obj, nil
		}
		return releaseErrored, obj, err
	}

	// mark the cluster only now, so a mark always means the cleaner deleted the release.
	// If this fails, the next pass marks it from the release's annotation.
	if err := markDeletedByCleaner(ctx, c, cluster, obj, time.Now()); err != nil {
		log.Error(err, "unable to mark the cluster as deleted by cluster-cleaner")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
	}
	return releaseDeleted, obj, nil
}

// chartRefKey returns the OCIRepository a HelmRelease's spec.chartRef points to. App
// CRs reference a shared Catalog and have none.
func chartRefKey(obj ctrlclient.Object) (ctrlclient.ObjectKey, bool) {
	hr, ok := obj.(*helmv2.HelmRelease)
	if !ok || hr.Spec.ChartRef == nil || hr.Spec.ChartRef.Kind != sourcev1.OCIRepositoryKind {
		return ctrlclient.ObjectKey{}, false
	}
	return ociRepositoryKey(hr.Spec.ChartRef, hr.Namespace), true
}

// chartRefOCIRepository returns the OCIRepository at key when it may be deleted with
// the release: not one outside the cluster's namespace, not a GitOps-managed one, not a
// labelled one while the cleaner may not remove the label, nor one a HelmRelease other
// than release still references. It reads from the API server. It returns nil for
// one it keeps, for one that does not exist, and when a read fails.
func chartRefOCIRepository(ctx context.Context, log logr.Logger, pd *preventDeletionClearer, cluster *capi.Cluster, release, key ctrlclient.ObjectKey) *sourcev1.OCIRepository {
	// an OCIRepository outside the cluster's namespace is shared infrastructure
	if key.Namespace != cluster.Namespace {
		log.Info(fmt.Sprintf("OCIRepository %s/%s is not in the cluster's namespace. It will be kept", key.Namespace, key.Name))
		return nil
	}
	// from the API server: the cache may not have seen a Flux label or another reference
	oci := &sourcev1.OCIRepository{}
	if err := pd.reader.Get(ctx, key, oci); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "unable to get OCIRepository for cluster")
			ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		}
		return nil
	}

	if _, ok := oci.GetLabels()[fluxLabel]; ok {
		log.Info(fmt.Sprintf("Found label %s in OCIRepository. It will be kept", fluxLabel))
		return nil
	}

	if reason := pd.keepReason(nil, sourcev1.OCIRepositoryKind, oci); reason != "" {
		log.Info(fmt.Sprintf("%s. It will be kept", reason))
		return nil
	}

	stillReferenced, err := ociRepositoryStillReferenced(ctx, pd.reader, release, key)
	if err != nil {
		log.Error(err, "unable to check whether OCIRepository is still referenced")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return nil
	}
	if stillReferenced {
		log.Info(fmt.Sprintf("OCIRepository %s/%s is still referenced by another HelmRelease. It will be kept", key.Namespace, key.Name))
		return nil
	}

	return oci
}

// deleteChartRefOCIRepository best-effort deletes the release's OCIRepository at key,
// and the ResourceSet that renders it, if any. With the switch off, it leaves a
// labelled OCIRepository and every ResourceSet alone, as before the switch existed.
// Any failure here is logged and counted but never fails the caller: the cluster's
// release has already been torn down by this point.
func deleteChartRefOCIRepository(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster, release, key ctrlclient.ObjectKey) {
	oci := chartRefOCIRepository(ctx, log, pd, cluster, release, key)
	if oci == nil {
		return
	}

	// a migrated cluster's OCIRepository is rendered by a ResourceSet, which would
	// render it again: delete the ResourceSet first
	plan, err := planResourceSetDeletion(ctx, log, pd, oci)
	if err != nil {
		log.Error(err, "unable to delete ResourceSet of OCIRepository for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return
	}
	if plan.keep {
		return
	}

	// remove the OCIRepository's label before deleting its ResourceSet, so flux-operator
	// can prune it
	if err := pd.clear(ctx, log, c, sourcev1.OCIRepositoryKind, oci); err != nil {
		log.Error(err, "unable to remove the prevent-deletion label from the OCIRepository")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return
	}
	if err := plan.execute(ctx, log, c, pd); err != nil {
		log.Error(err, "unable to delete ResourceSet of OCIRepository for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return
	}

	if err := c.Delete(ctx, oci, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		log.Error(err, "unable to delete OCIRepository for cluster")
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return
	}
	log.Info(fmt.Sprintf("OCIRepository %s/%s was deleted", oci.GetNamespace(), oci.GetName()))
}

// ociRepositoryStillReferenced lists all HelmReleases cluster-wide and checks whether
// any HelmRelease other than the one being deleted still points its chartRef at the
// given OCIRepository, so we don't delete a chart shared by another cluster's release.
func ociRepositoryStillReferenced(ctx context.Context, c ctrlclient.Reader, deleting, ociKey ctrlclient.ObjectKey) (bool, error) {
	continueToken := ""
	for {
		var list helmv2.HelmReleaseList
		if err := c.List(ctx, &list, ctrlclient.Limit(listPageSize), ctrlclient.Continue(continueToken)); err != nil {
			return false, err
		}
		for i := range list.Items {
			other := &list.Items[i]
			if other.Name == deleting.Name && other.Namespace == deleting.Namespace {
				continue
			}
			if other.Spec.ChartRef == nil || other.Spec.ChartRef.Kind != sourcev1.OCIRepositoryKind {
				continue
			}
			if ociRepositoryKey(other.Spec.ChartRef, other.Namespace) == ociKey {
				return true, nil
			}
		}
		continueToken = list.GetContinue()
		if continueToken == "" {
			return false, nil
		}
	}
}

// ociRepositoryKey resolves the namespaced name a chartRef points at, defaulting the
// namespace to the owning HelmRelease's own when the reference leaves it unset.
func ociRepositoryKey(ref *helmv2.CrossNamespaceSourceReference, ownerNamespace string) ctrlclient.ObjectKey {
	namespace := ref.Namespace
	if namespace == "" {
		namespace = ownerNamespace
	}
	return ctrlclient.ObjectKey{Name: ref.Name, Namespace: namespace}
}

func deleteReleaseObj(ctx context.Context, log logr.Logger, c ctrlclient.Client, cluster *capi.Cluster, kind string, obj ctrlclient.Object) error {
	log.Info(fmt.Sprintf("%s %s/%s is being deleted", kind, obj.GetNamespace(), obj.GetName()))
	if err := deleteUnchanged(ctx, c, obj); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info(fmt.Sprintf("%s %s/%s is already gone", kind, obj.GetNamespace(), obj.GetName()))
			return err
		}
		if apierrors.IsConflict(err) {
			log.Info(fmt.Sprintf("%s %s/%s changed since it was read. It will be checked again", kind, obj.GetNamespace(), obj.GetName()))
			return err
		}
		log.Error(err, fmt.Sprintf("unable to delete %s for cluster", kind))
		ErrorsTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
		return err
	}
	log.Info(fmt.Sprintf("%s %s/%s was deleted", kind, obj.GetNamespace(), obj.GetName()))
	return nil
}

func (r *ClusterReconciler) clearer(cluster *capi.Cluster) *preventDeletionClearer {
	pd := &preventDeletionClearer{enabled: r.ClearPreventDeletion, recorder: r.recorder, cluster: cluster, reader: r.reader()}
	switch {
	case !r.ClearPreventDeletion:
		pd.offReason = "--clear-prevent-deletion is off"
	case cluster.Namespace == managementClusterNamespace:
		// the management cluster's own Cluster lives here: never remove its label
		pd.enabled = false
		pd.offReason = fmt.Sprintf("the cluster is in namespace %s, where the label is never removed", managementClusterNamespace)
	}
	return pd
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&capi.Cluster{}, builder.WithPredicates(clusterEventFilter())).
		Complete(r)
	if err != nil {
		return errors.Wrap(err, "failed setting up with a controller manager")
	}

	r.recorder = mgr.GetEventRecorderFor("cluster-controller")
	return nil
}

// clusterEventFilter skips Cluster updates that change only its status, which CAPI makes
// often while a cluster is created or torn down. Setting the deletion timestamp changes
// the generation, so it still triggers a reconcile; time-based checks requeue.
func clusterEventFilter() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}, predicate.AnnotationChangedPredicate{})
}

func (r *ClusterReconciler) submitClusterDeletionEvent(cluster *capi.Cluster, message string) {
	r.recorder.Eventf(cluster, corev1.EventTypeNormal, "ClusterMarkedForDeletion", "%s", message)
}
