package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/giantswarm/k8smetadata/pkg/label"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The giantswarm.io/prevent-deletion label is set by default on the resources that
// `kubectl gs template cluster` generates since v7.0.0: the cluster HelmRelease, its
// OCIRepository and user-config ConfigMap, and, through the chart value
// global.metadata.preventDeletion, the Cluster CR and the provider's infrastructure
// object (AWSCluster, AzureCluster, VSphereCluster, VCDCluster, AzureASOManagedCluster,
// AzureASOManagedControlPlane). The converter also sets it on the ResourceSet and
// ResourceSetInputProvider that wrap a migrated cluster's OCIRepository. The
// block-resource-deletion-if-has-prevent-deletion-label Kyverno policy refuses DELETE
// on every labelled object, including the deletes Helm and CAPI send while tearing the
// cluster down.
//
// Because the label is a default, it does not say that anyone wants to keep a test
// cluster: keep-until and the ignore annotation do. So, when --clear-prevent-deletion
// is on, and only for a cluster the cleaner has already decided to delete, it removes
// the label from each object right before deleting it. GitOps-managed objects are never
// touched.

const (
	// resourceSetNameLabel and resourceSetNamespaceLabel are set by flux-operator on
	// every object a ResourceSet renders, pointing at the owning ResourceSet.
	resourceSetNameLabel      = "resourceset.fluxcd.controlplane.io/name"
	resourceSetNamespaceLabel = "resourceset.fluxcd.controlplane.io/namespace"

	resourceSetInputProviderKind = "ResourceSetInputProvider"
	clusterKind                  = "Cluster"
	configMapKind                = "ConfigMap"

	// deletedByCleanerAnnotation marks a Cluster whose release the cleaner deleted, with
	// the time it did, so later reconciles finish the deletion
	deletedByCleanerAnnotation = "cluster-cleaner.giantswarm.io/deleted-at"

	// ociRepositoryAnnotation records, next to deletedByCleanerAnnotation, the
	// namespace/name of the release's OCIRepository, so it can still be deleted once the
	// HelmRelease is gone
	ociRepositoryAnnotation = "cluster-cleaner.giantswarm.io/oci-repository"

	// releaseDeletedByCleanerAnnotation marks a release the cleaner is about to delete, so
	// a deleting release carrying it is known to be the cleaner's deletion
	releaseDeletedByCleanerAnnotation = "cluster-cleaner.giantswarm.io/deleting"

	// managementClusterNamespace holds the management cluster's own Cluster: the cleaner
	// never removes the prevent-deletion label there
	managementClusterNamespace = "org-giantswarm"

	// ownDeletionWindow is how far apart the cleaner's annotation on a release and the
	// start of its deletion may be, either way, for the deletion to count as the cleaner's
	ownDeletionWindow = 10 * time.Minute

	// finishDeadline is how long after marking a cluster the cleaner keeps finishing its
	// deletion, like the 7 days after which it leaves clusters alone
	finishDeadline = 7 * 24 * time.Hour

	// listPageSize bounds how many objects one uncached list call returns
	listPageSize = 50

	// keys of the references in a ResourceSet's spec.inputsFrom and spec.dependsOn
	refKindKey = "kind"
	refNameKey = "name"
)

var (
	fluxOperatorGroupVersion    = schema.GroupVersion{Group: "fluxcd.controlplane.io", Version: "v1"}
	resourceSetGVK              = fluxOperatorGroupVersion.WithKind("ResourceSet")
	resourceSetListGVK          = fluxOperatorGroupVersion.WithKind("ResourceSetList")
	resourceSetInputProviderGVK = fluxOperatorGroupVersion.WithKind(resourceSetInputProviderKind)
)

func hasPreventDeletionLabel(obj ctrlclient.Object) bool {
	_, ok := obj.GetLabels()[label.PreventDeletion]
	return ok
}

// preventDeletionClearer removes the giantswarm.io/prevent-deletion label from the
// resources of one cluster the cleaner is deleting, and records every removal as an
// event on the Cluster, a log line and a metric.
//
// It only acts when enabled (--clear-prevent-deletion). Off, it leaves the label in
// place and the Kyverno policy refuses the delete, as it would have before.
type preventDeletionClearer struct {
	enabled bool
	// offReason says why the cleaner may not remove the label, when it may not
	offReason string
	recorder  record.EventRecorder
	cluster   *capi.Cluster
	// reader reads from the API server, bypassing the cache
	reader ctrlclient.Reader
}

func (p *preventDeletionClearer) on() bool {
	return p != nil && p.enabled
}

// keepReason says why the cluster, or the object of the given kind, must be left alone
// when the cleaner may not remove the label and one of them carries it, or "" otherwise.
// Either may be nil.
func (p *preventDeletionClearer) keepReason(cluster *capi.Cluster, kind string, obj ctrlclient.Object) string {
	if p.on() {
		return ""
	}
	if cluster != nil && hasPreventDeletionLabel(cluster) {
		return fmt.Sprintf("%s %s/%s has label %s and %s", clusterKind, cluster.Namespace, cluster.Name, label.PreventDeletion, p.offReason)
	}
	if obj != nil && hasPreventDeletionLabel(obj) {
		return fmt.Sprintf("%s %s/%s has label %s and %s", kind, obj.GetNamespace(), obj.GetName(), label.PreventDeletion, p.offReason)
	}
	return ""
}

// clear removes the label from obj with a merge patch. It is a no-op when the label is
// absent or the object is already gone.
func (p *preventDeletionClearer) clear(ctx context.Context, log logr.Logger, c ctrlclient.Client, kind string, obj ctrlclient.Object) error {
	if !hasPreventDeletionLabel(obj) {
		return nil
	}
	if !p.on() {
		log.Info(fmt.Sprintf("%s %s/%s has label %s and %s. Its deletion will be refused", kind, obj.GetNamespace(), obj.GetName(), label.PreventDeletion, p.offReason))
		return nil
	}

	// obj may come from the cache: only record a removal the server still needs
	fresh, ok := obj.DeepCopyObject().(ctrlclient.Object)
	if !ok {
		return errors.Errorf("unable to copy %s %s/%s", kind, obj.GetNamespace(), obj.GetName())
	}
	if err := p.reader.Get(ctx, ctrlclient.ObjectKeyFromObject(obj), fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err, "unable to get %s %s/%s", kind, obj.GetNamespace(), obj.GetName())
	}
	if !hasPreventDeletionLabel(fresh) {
		return nil
	}
	return p.patchOff(ctx, log, c, kind, obj)
}

// patchOff removes the label from obj, read from the API server, and records it.
func (p *preventDeletionClearer) patchOff(ctx context.Context, log logr.Logger, c ctrlclient.Client, kind string, obj ctrlclient.Object) error {
	patch := fmt.Appendf(nil, `{"metadata":{"labels":{%q:null}}}`, label.PreventDeletion)
	if err := c.Patch(ctx, obj, ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err, "unable to remove label %s from %s %s/%s", label.PreventDeletion, kind, obj.GetNamespace(), obj.GetName())
	}

	PreventDeletionClearedTotal.WithLabelValues(p.cluster.Name, p.cluster.Namespace).Inc()
	if p.recorder != nil {
		p.recorder.Eventf(p.cluster, corev1.EventTypeNormal, "PreventDeletionLabelRemoved",
			"Removed label %s from %s %s/%s to delete it", label.PreventDeletion, kind, obj.GetNamespace(), obj.GetName())
	}
	log.Info(fmt.Sprintf("Removed label %s from %s %s/%s", label.PreventDeletion, kind, obj.GetNamespace(), obj.GetName()))
	return nil
}

// clearClusterObjects removes the label from the Cluster CR and from the objects its
// spec.infrastructureRef and spec.controlPlaneRef point to, so Helm and CAPI can delete
// them while tearing the cluster down. It returns true, and touches nothing, when one
// of those objects is GitOps-managed. While the cleaner may not remove the label, it
// does not read the referenced objects at all.
func (p *preventDeletionClearer) clearClusterObjects(ctx context.Context, log logr.Logger, c ctrlclient.Client, cluster *capi.Cluster) (bool, error) {
	if !p.on() {
		return false, p.clear(ctx, log, c, clusterKind, cluster)
	}
	refs, err := p.clusterRefObjects(ctx, log, c, cluster)
	if err != nil {
		return false, err
	}
	for _, obj := range refs {
		if _, ok := obj.GetLabels()[fluxLabel]; ok {
			log.Info(fmt.Sprintf("Found label %s in %s %s/%s. Cluster will be ignored for deletion", fluxLabel, obj.GetKind(), obj.GetNamespace(), obj.GetName()))
			return true, nil
		}
	}
	if err := p.clear(ctx, log, c, clusterKind, cluster); err != nil {
		return false, err
	}
	for _, obj := range refs {
		if err := p.clear(ctx, log, c, obj.GetKind(), obj); err != nil {
			return false, err
		}
	}
	return false, nil
}

// fresh reads obj from the API server. It returns nil when the object is gone.
func (p *preventDeletionClearer) fresh(ctx context.Context, obj ctrlclient.Object) (ctrlclient.Object, error) {
	got, ok := obj.DeepCopyObject().(ctrlclient.Object)
	if !ok {
		return nil, errors.Errorf("unable to copy %s/%s", obj.GetNamespace(), obj.GetName())
	}
	if err := p.reader.Get(ctx, ctrlclient.ObjectKeyFromObject(obj), got); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, errors.Wrapf(err, "unable to get %s/%s", obj.GetNamespace(), obj.GetName())
	}
	return got, nil
}

// serverCluster reads the cluster from the API server. It returns nil when it is gone.
func (p *preventDeletionClearer) serverCluster(ctx context.Context, cluster *capi.Cluster) (*capi.Cluster, error) {
	got, err := p.fresh(ctx, cluster)
	if err != nil || got == nil {
		return nil, err
	}
	server, ok := got.(*capi.Cluster)
	if !ok {
		return nil, errors.Errorf("unable to read cluster %s/%s", cluster.Namespace, cluster.Name)
	}
	return server, nil
}

// deleteUnchanged deletes obj only while it still has the resource version it has now. A
// change since the read, such as a keep-until label, an ignore annotation, a Flux label
// or a suspend, makes the API server answer with a conflict instead of deleting it.
func deleteUnchanged(ctx context.Context, c ctrlclient.Client, obj ctrlclient.Object) error {
	rv := obj.GetResourceVersion()
	return c.Delete(ctx, obj,
		ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground),
		ctrlclient.Preconditions{ResourceVersion: &rv})
}

// clusterBeforeDelete reads the cluster from the API server right before the cleaner
// deletes it, after the keep rules were read at the start of the pass and the labels
// removed since. It returns nil when the cluster is gone, and why it must be kept now
// when a rule was added in between. The caller deletes the returned copy with
// deleteUnchanged, so a change after this read stops the delete too.
func (p *preventDeletionClearer) clusterBeforeDelete(ctx context.Context, cluster *capi.Cluster) (*capi.Cluster, string, error) {
	server, err := p.serverCluster(ctx, cluster)
	if err != nil || server == nil {
		return nil, "", err
	}
	if reason := clusterKeepReason(server); reason != "" {
		return server, reason, nil
	}
	return server, p.keepReason(server, "", nil), nil
}

// annotateRelease sets releaseDeletedByCleanerAnnotation on the release to the time of
// this attempt. While the cleaner may not remove the label it has no permission to
// patch a HelmRelease, and skips it: the Cluster's mark is all it has then.
func (p *preventDeletionClearer) annotateRelease(ctx context.Context, c ctrlclient.Client, kind string, obj ctrlclient.Object) error {
	if !p.on() {
		return nil
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, releaseDeletedByCleanerAnnotation, time.Now().UTC().Format(time.RFC3339))
	// a release gone in the meantime is no error: deleting it reports it gone
	if err := c.Patch(ctx, obj, ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "unable to annotate %s %s/%s", kind, obj.GetNamespace(), obj.GetName())
	}
	return nil
}

// unannotateRelease takes releaseDeletedByCleanerAnnotation off a release the cleaner
// annotated but then did not delete, so a later pass does not take someone else's deletion
// of it for the cleaner's own. It is best effort: a failure is only logged.
func (p *preventDeletionClearer) unannotateRelease(ctx context.Context, log logr.Logger, c ctrlclient.Client, obj ctrlclient.Object) {
	if !p.on() {
		return
	}
	patch := fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null}}}`, releaseDeletedByCleanerAnnotation)
	if err := c.Patch(ctx, obj, ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, fmt.Sprintf("unable to remove the annotation %s from %s/%s", releaseDeletedByCleanerAnnotation, obj.GetNamespace(), obj.GetName()))
	}
}

// ownDeletion reports whether the release's deletion is the cleaner's: it is deleting
// and started within ownDeletionWindow of the cleaner's annotation. A release whose
// delete failed keeps the annotation, so a much later delete by someone else does not
// count. It returns the annotation's time.
func ownDeletion(obj ctrlclient.Object) (time.Time, bool) {
	deleting := obj.GetDeletionTimestamp()
	if deleting.IsZero() {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, obj.GetAnnotations()[releaseDeletedByCleanerAnnotation])
	if err != nil {
		return time.Time{}, false
	}
	// The cleaner only annotates a release its uncached read shows as not deleting. The
	// deletion looks earlier than the annotation when the pod's clock is ahead of the API
	// server's, or when someone else deleted the release between that read and the
	// annotation, and then the cleaner's own delete succeeds too: allow the same window
	// both ways.
	since := deleting.Sub(at)
	return at, since >= -ownDeletionWindow && since <= ownDeletionWindow
}

// countIgnored counts a cluster the cleaner leaves alone in deletion_ignored_total,
// unless the cleaner marked it: it counted that cluster when it deleted its release, and
// does not count it as ignored again, whatever keeps it afterwards.
func countIgnored(cluster *capi.Cluster) {
	if markedByCleaner(cluster) {
		return
	}
	IgnoredTotal.WithLabelValues(cluster.Name, cluster.Namespace).Inc()
}

// markedByCleaner reports whether the cleaner deleted, or started deleting, the
// cluster's release.
func markedByCleaner(cluster *capi.Cluster) bool {
	_, ok := cluster.Annotations[deletedByCleanerAnnotation]
	return ok
}

// markDeletedByCleaner sets deletedByCleanerAnnotation on the Cluster, and the release's
// OCIRepository in ociRepositoryAnnotation, unless the Cluster is marked already.
func markDeletedByCleaner(ctx context.Context, c ctrlclient.Client, cluster *capi.Cluster, release ctrlclient.Object, at time.Time) error {
	if markedByCleaner(cluster) {
		return nil
	}
	annotations := map[string]string{deletedByCleanerAnnotation: at.UTC().Format(time.RFC3339)}
	if key, ok := chartRefKey(release); ok {
		annotations[ociRepositoryAnnotation] = key.String()
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return errors.Wrap(err, "unable to build annotation patch")
	}
	if err := c.Patch(ctx, cluster, ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil {
		return errors.Wrap(err, "unable to annotate cluster")
	}
	// the patch updates cluster from the API server's answer, mark included
	return nil
}

// recordedOCIRepository returns the OCIRepository markDeletedByCleaner recorded.
func recordedOCIRepository(cluster *capi.Cluster) (ctrlclient.ObjectKey, bool) {
	namespace, name, ok := strings.Cut(cluster.Annotations[ociRepositoryAnnotation], "/")
	if !ok || namespace == "" || name == "" {
		return ctrlclient.ObjectKey{}, false
	}
	return ctrlclient.ObjectKey{Namespace: namespace, Name: name}, true
}

// finishKeepReason says why a Cluster the cleaner started deleting must now be left
// alone, because someone has since asked to keep it or the deadline passed, or "".
func finishKeepReason(cluster *capi.Cluster) string {
	marked, err := time.Parse(time.RFC3339, cluster.Annotations[deletedByCleanerAnnotation])
	if err != nil {
		return fmt.Sprintf("Its annotation %s is not a time", deletedByCleanerAnnotation)
	}
	if time.Since(marked) > finishDeadline {
		return fmt.Sprintf("It was marked by cluster-cleaner more than %s ago", finishDeadline)
	}
	return clusterKeepReason(cluster)
}

// clusterKeepReason returns why the cluster must be kept now, even if the cleaner
// started deleting it: it became GitOps-managed, or got the ignore annotation or a
// keep-until label. It returns "" if nothing keeps it.
func clusterKeepReason(cluster *capi.Cluster) string {
	if _, ok := cluster.Labels[fluxLabel]; ok {
		return fmt.Sprintf("Found label %s", fluxLabel)
	}
	if _, ok := cluster.Annotations[ignoreClusterDeletion]; ok {
		return fmt.Sprintf("Found annotation %s", ignoreClusterDeletion)
	}
	if v, ok := cluster.Labels[keepUntil]; ok {
		t, err := time.Parse(keepUntilTimeLayout, v)
		if err != nil || time.Now().UTC().Before(t.AddDate(0, 0, 1)) {
			return fmt.Sprintf("Found label %s", keepUntil)
		}
	}
	return ""
}

// clusterRefObjects returns the objects the Cluster's spec.infrastructureRef and
// spec.controlPlaneRef point to. A ref to a kind the API server does not serve, or the
// cleaner may not read, or to an object that does not exist, is skipped: the cluster is
// then deleted as it was before the cleaner removed labels.
func (p *preventDeletionClearer) clusterRefObjects(ctx context.Context, log logr.Logger, c ctrlclient.Client, cluster *capi.Cluster) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	for _, ref := range []capi.ContractVersionedObjectReference{cluster.Spec.InfrastructureRef, cluster.Spec.ControlPlaneRef} {
		if !ref.IsDefined() {
			continue
		}
		mapping, err := c.RESTMapper().RESTMapping(ref.GroupKind())
		if err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, errors.Wrapf(err, "unable to resolve %s of cluster %s/%s", ref.GroupKind(), cluster.Namespace, cluster.Name)
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(mapping.GroupVersionKind)
		if err := p.reader.Get(ctx, ctrlclient.ObjectKey{Name: ref.Name, Namespace: cluster.Namespace}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if apierrors.IsForbidden(err) {
				log.Info(fmt.Sprintf("Not allowed to read %s %s/%s. Its label %s, if any, stays", ref.Kind, cluster.Namespace, ref.Name, label.PreventDeletion))
				continue
			}
			return nil, errors.Wrapf(err, "unable to get %s %s/%s", ref.Kind, cluster.Namespace, ref.Name)
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

// clearAndDelete removes the prevent-deletion label from obj, then deletes it.
// A NotFound on delete is not an error.
func clearAndDelete(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer, kind string, obj ctrlclient.Object) error {
	if err := pd.clear(ctx, log, c, kind, obj); err != nil {
		return err
	}
	if err := c.Delete(ctx, obj, ctrlclient.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err, "unable to delete %s %s/%s", kind, obj.GetNamespace(), obj.GetName())
	}
	log.Info(fmt.Sprintf("%s %s/%s was deleted", kind, obj.GetNamespace(), obj.GetName()))
	return nil
}

// resourceSetDeletion is what deleting an OCIRepository rendered by a ResourceSet
// involves: the ResourceSet, which would render it again, and the
// ResourceSetInputProviders only it reads.
type resourceSetDeletion struct {
	// keep is true when the OCIRepository, its ResourceSet and providers must stay
	keep bool

	resourceSet *unstructured.Unstructured
	providers   []*unstructured.Unstructured
}

// planResourceSetDeletion works out what deleting the OCIRepository involves. An
// OCIRepository without flux-operator's owner labels, or whose ResourceSet is gone or
// not served, needs nothing more, and with the switch off the cleaner leaves
// ResourceSets alone, as before the switch existed. The OCIRepository is kept when its
// ResourceSet is GitOps-managed, rendered by another ResourceSet, or renders more.
func planResourceSetDeletion(ctx context.Context, log logr.Logger, pd *preventDeletionClearer, oci ctrlclient.Object) (resourceSetDeletion, error) {
	name := oci.GetLabels()[resourceSetNameLabel]
	namespace := oci.GetLabels()[resourceSetNamespaceLabel]
	if name == "" || namespace == "" || !pd.on() {
		return resourceSetDeletion{}, nil
	}

	rs := &unstructured.Unstructured{}
	rs.SetGroupVersionKind(resourceSetGVK)
	if err := pd.reader.Get(ctx, ctrlclient.ObjectKey{Name: name, Namespace: namespace}, rs); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return resourceSetDeletion{}, nil
		}
		return resourceSetDeletion{}, errors.Wrapf(err, "unable to get ResourceSet %s/%s", namespace, name)
	}

	if _, ok := rs.GetLabels()[fluxLabel]; ok {
		log.Info(fmt.Sprintf("Found label %s in ResourceSet %s/%s. It and its OCIRepository will be kept", fluxLabel, namespace, name))
		return resourceSetDeletion{keep: true}, nil
	}
	// a parent ResourceSet would render it again
	if parent := rs.GetLabels()[resourceSetNameLabel]; parent != "" {
		log.Info(fmt.Sprintf("ResourceSet %s/%s is rendered by ResourceSet %s. It and its OCIRepository will be kept", namespace, name, parent))
		return resourceSetDeletion{keep: true}, nil
	}
	// deleting a ResourceSet deletes everything it rendered
	reason, err := inventoryKeepReason(rs, oci)
	if err != nil {
		return resourceSetDeletion{}, err
	}
	if reason != "" {
		log.Info(fmt.Sprintf("ResourceSet %s/%s %s. It and its OCIRepository will be kept", namespace, name, reason))
		return resourceSetDeletion{keep: true}, nil
	}

	providers, err := deletableInputProviders(ctx, log, pd.reader, rs)
	if err != nil {
		return resourceSetDeletion{}, err
	}

	return resourceSetDeletion{resourceSet: rs, providers: providers}, nil
}

// inventoryKeepReason says why the ResourceSet may render more than the OCIRepository,
// going by its status.inventory, or "" when the inventory lists only the OCIRepository.
func inventoryKeepReason(rs *unstructured.Unstructured, oci ctrlclient.Object) (string, error) {
	entries, err := inventoryEntries(rs)
	if err != nil {
		return "", err
	}
	own := fmt.Sprintf("%s_%s_%s_%s", oci.GetNamespace(), oci.GetName(), sourcev1.GroupVersion.Group, sourcev1.OCIRepositoryKind)
	var others []string
	found := false
	for _, id := range entries {
		if id == own {
			found = true
			continue
		}
		others = append(others, id)
	}
	switch {
	case len(others) > 0:
		return fmt.Sprintf("also renders %v", others), nil
	case !found:
		// no inventory, for example before its first successful reconcile: what it
		// renders is unknown
		return "has no inventory listing the OCIRepository", nil
	}
	return "", nil
}

// inventoryEntries returns the ids in the ResourceSet's status.inventory, as
// flux-operator records them (namespace_name_group_kind).
func inventoryEntries(rs *unstructured.Unstructured) ([]string, error) {
	entries, _, err := unstructured.NestedSlice(rs.Object, "status", "inventory", "entries")
	if err != nil {
		return nil, errors.Wrapf(err, "unable to read status.inventory of ResourceSet %s/%s", rs.GetNamespace(), rs.GetName())
	}
	var ids []string
	for _, e := range entries {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := entry["id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// execute deletes the providers, then the ResourceSet. In this order a failure leaves
// the ResourceSet, and with it the OCIRepository, for the next reconcile to find and
// retry; flux-operator tears a deleted ResourceSet down without reading its inputs.
func (d resourceSetDeletion) execute(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer) error {
	if d.keep || d.resourceSet == nil {
		return nil
	}
	for _, p := range d.providers {
		if err := clearAndDelete(ctx, log, c, pd, resourceSetInputProviderKind, p); err != nil {
			return err
		}
	}
	return clearAndDelete(ctx, log, c, pd, d.resourceSet.GetKind(), d.resourceSet)
}

// deletableInputProviders returns the ResourceSetInputProviders the ResourceSet reads by
// name that may be deleted with it: not GitOps-managed, and not possibly read by any
// other ResourceSet. Providers this ResourceSet picks by a selector are left alone.
func deletableInputProviders(ctx context.Context, log logr.Logger, reader ctrlclient.Reader, rs *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	names, err := inputProviderNames(rs)
	if err != nil || len(names) == 0 {
		return nil, err
	}

	var providers []*unstructured.Unstructured
	for _, name := range names {
		rsip := &unstructured.Unstructured{}
		rsip.SetGroupVersionKind(resourceSetInputProviderGVK)
		if err := reader.Get(ctx, ctrlclient.ObjectKey{Name: name, Namespace: rs.GetNamespace()}, rsip); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return nil, errors.Wrapf(err, "unable to get ResourceSetInputProvider %s/%s", rs.GetNamespace(), name)
		}

		if _, ok := rsip.GetLabels()[fluxLabel]; ok {
			log.Info(fmt.Sprintf("Found label %s in ResourceSetInputProvider %s/%s. It will be kept", fluxLabel, rs.GetNamespace(), name))
			continue
		}

		stillRead, err := inputProviderStillRead(ctx, reader, rs, name)
		if err != nil {
			return nil, err
		}
		if stillRead {
			log.Info(fmt.Sprintf("ResourceSetInputProvider %s/%s may still be read by another ResourceSet. It will be kept", rs.GetNamespace(), name))
			continue
		}

		providers = append(providers, rsip)
	}
	return providers, nil
}

// inputProviderStillRead reports whether a ResourceSet other than rs may read the named
// provider. It lists ResourceSets page by page, to keep memory use low.
func inputProviderStillRead(ctx context.Context, reader ctrlclient.Reader, rs *unstructured.Unstructured, name string) (bool, error) {
	continueToken := ""
	for {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(resourceSetListGVK)
		if err := reader.List(ctx, list, ctrlclient.Limit(listPageSize), ctrlclient.Continue(continueToken)); err != nil {
			return false, errors.Wrap(err, "unable to list ResourceSets")
		}
		for i := range list.Items {
			other := &list.Items[i]
			if other.GetName() == rs.GetName() && other.GetNamespace() == rs.GetNamespace() {
				continue
			}
			read, err := readsInputProvider(other, rs.GetNamespace(), name)
			if err != nil || read {
				return read, err
			}
		}
		continueToken = list.GetContinue()
		if continueToken == "" {
			return false, nil
		}
	}
}

// isInputProviderRef reports whether an inputsFrom entry refers to a
// ResourceSetInputProvider. flux-operator treats a missing kind as one.
func isInputProviderRef(ref map[string]any) bool {
	kind, _ := ref[refKindKey].(string)
	return kind == "" || kind == resourceSetInputProviderKind
}

// inputProviderNames returns the names of the ResourceSetInputProviders a ResourceSet
// reads by name from spec.inputsFrom, in its own namespace.
func inputProviderNames(rs *unstructured.Unstructured) ([]string, error) {
	inputsFrom, _, err := unstructured.NestedSlice(rs.Object, "spec", "inputsFrom")
	if err != nil {
		return nil, errors.Wrapf(err, "unable to read spec.inputsFrom of ResourceSet %s/%s", rs.GetNamespace(), rs.GetName())
	}

	var names []string
	for _, in := range inputsFrom {
		ref, ok := in.(map[string]any)
		if !ok || !isInputProviderRef(ref) {
			continue
		}
		if name, _ := ref[refNameKey].(string); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// readsInputProvider reports whether a ResourceSet may read the named provider: by name
// or by selector in spec.inputsFrom (same namespace only), or in spec.dependsOn. A
// selector counts as a read without evaluating it, to stay on the safe side.
func readsInputProvider(rs *unstructured.Unstructured, namespace, name string) (bool, error) {
	if rs.GetNamespace() == namespace {
		inputsFrom, _, err := unstructured.NestedSlice(rs.Object, "spec", "inputsFrom")
		if err != nil {
			return false, errors.Wrapf(err, "unable to read spec.inputsFrom of ResourceSet %s/%s", rs.GetNamespace(), rs.GetName())
		}
		for _, in := range inputsFrom {
			ref, ok := in.(map[string]any)
			if !ok || !isInputProviderRef(ref) {
				continue
			}
			refName, _ := ref[refNameKey].(string)
			_, hasSelector := ref["selector"]
			if refName == name || (refName == "" && hasSelector) {
				return true, nil
			}
		}
	}

	dependsOn, _, err := unstructured.NestedSlice(rs.Object, "spec", "dependsOn")
	if err != nil {
		return false, errors.Wrapf(err, "unable to read spec.dependsOn of ResourceSet %s/%s", rs.GetNamespace(), rs.GetName())
	}
	for _, d := range dependsOn {
		dep, ok := d.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := dep[refKindKey].(string)
		depName, _ := dep[refNameKey].(string)
		depNamespace, _ := dep["namespace"].(string)
		if depNamespace == "" {
			depNamespace = rs.GetNamespace()
		}
		if kind == resourceSetInputProviderKind && depName == name && depNamespace == namespace {
			return true, nil
		}
	}
	return false, nil
}

// clusterConfigMaps lists the cluster's ConfigMaps that match selector, from the API
// server: a cached list would make the cache hold every ConfigMap on the management
// cluster.
func (p *preventDeletionClearer) clusterConfigMaps(ctx context.Context, cluster *capi.Cluster, selector labels.Selector) ([]corev1.ConfigMap, error) {
	var list corev1.ConfigMapList
	if err := p.reader.List(ctx, &list, ctrlclient.InNamespace(cluster.GetNamespace()), ctrlclient.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, errors.Wrapf(err, "unable to list ConfigMaps of cluster %s/%s", cluster.GetNamespace(), cluster.GetName())
	}
	return list.Items, nil
}

// clearConfigMapsPreventDeletion removes the label from the cluster's ConfigMaps that
// match selector, such as the user config, so the cleaner can delete them all at once.
func clearConfigMapsPreventDeletion(ctx context.Context, log logr.Logger, c ctrlclient.Client, pd *preventDeletionClearer, cluster *capi.Cluster, selector labels.Selector) error {
	if !pd.on() {
		return nil
	}
	items, err := pd.clusterConfigMaps(ctx, cluster, selector)
	if err != nil {
		return err
	}
	// the list came from the API server: no need to read each ConfigMap again
	for i := range items {
		if !hasPreventDeletionLabel(&items[i]) {
			continue
		}
		if err := pd.patchOff(ctx, log, c, configMapKind, &items[i]); err != nil {
			return err
		}
	}
	return nil
}

// deletionWarning is the message of the ClusterMarkedForDeletion event. When the cleaner
// removes prevent-deletion labels, it says so, and how to keep the cluster.
func (r *ClusterReconciler) deletionWarning(cluster *capi.Cluster) string {
	msg := fmt.Sprintf("Cluster will be deleted in aprox. %v min.", deletionTime(cluster))
	if r.clearer(cluster).on() {
		msg += fmt.Sprintf(" The %s label does not keep it: set the %s label to keep it.", label.PreventDeletion, keepUntil)
	}
	return msg
}

// logDryRunClears logs, in dry run, each prevent-deletion label a real run would remove
// from the cluster's resources, each ResourceSet and provider it would delete, and when
// it would skip the cluster for a label it may not remove. It uses the same lookups and
// keep rules as the real deletion.
func (r *ClusterReconciler) logDryRunClears(ctx context.Context, log logr.Logger, cluster *capi.Cluster) {
	pd := r.clearer(cluster)

	would := func(kind string, obj ctrlclient.Object) {
		if pd.on() && hasPreventDeletionLabel(obj) {
			log.Info(fmt.Sprintf("DryRun: would remove label %s from %s %s/%s", label.PreventDeletion, kind, obj.GetNamespace(), obj.GetName()))
		}
	}
	wouldSkip := func(kind string, obj ctrlclient.Object) bool {
		if reason := pd.keepReason(cluster, kind, obj); reason != "" {
			log.Info(fmt.Sprintf("DryRun: would skip the cluster: %s", reason))
			return true
		}
		return false
	}
	wouldClusterObjects := func() bool {
		if !pd.on() {
			return true
		}
		refs, err := pd.clusterRefObjects(ctx, log, r.Client, cluster)
		if err != nil {
			log.Error(err, "DryRun: unable to read the cluster's infrastructure and control plane objects")
			return false
		}
		for _, obj := range refs {
			if _, ok := obj.GetLabels()[fluxLabel]; ok {
				log.Info(fmt.Sprintf("DryRun: would skip the cluster: found label %s in %s %s/%s", fluxLabel, obj.GetKind(), obj.GetNamespace(), obj.GetName()))
				return false
			}
		}
		would(clusterKind, cluster)
		for _, obj := range refs {
			would(obj.GetKind(), obj)
		}
		return true
	}

	if _, ok := cluster.Labels[clusterOperatorVersion]; ok {
		if !wouldSkip("", nil) {
			wouldClusterObjects()
		}
		return
	}
	if !hasChartAnnotations(cluster) && !hasHelmReleaseLabels(cluster) {
		return
	}

	kind, release, err := lookupRelease(ctx, r.Client, cluster)
	if err != nil {
		log.Error(err, "DryRun: unable to get release for cluster")
		return
	}
	if release == nil || releaseKeepReason(release) != "" || wouldSkip(kind, release) {
		return
	}
	if !wouldClusterObjects() {
		return
	}
	// a release a real run already deleted keeps its label; its leftovers still count,
	// unless someone else is deleting it
	if !release.GetDeletionTimestamp().IsZero() && !markedByCleaner(cluster) {
		log.Info("DryRun: would skip the cluster: its release is being deleted by someone else")
		return
	}
	if release.GetDeletionTimestamp().IsZero() {
		would(kind, release)
	}

	if key, ok := chartRefKey(release); ok {
		r.logDryRunOCIRepository(ctx, log, pd, cluster, ctrlclient.ObjectKeyFromObject(release), key, would)
	}

	if !pd.on() {
		return
	}
	items, err := pd.clusterConfigMaps(ctx, cluster, clusterConfigMapSelector(cluster))
	if err != nil {
		log.Error(err, "DryRun: unable to list ConfigMaps of cluster")
		return
	}
	for i := range items {
		would(configMapKind, &items[i])
	}
}

// logDryRunOCIRepository is logDryRunClears for the release's OCIRepository and the
// ResourceSet that renders it.
func (r *ClusterReconciler) logDryRunOCIRepository(ctx context.Context, log logr.Logger, pd *preventDeletionClearer, cluster *capi.Cluster, release, key ctrlclient.ObjectKey, would func(string, ctrlclient.Object)) {
	oci := chartRefOCIRepository(ctx, log, pd, cluster, release, key)
	if oci == nil {
		return
	}
	plan, err := planResourceSetDeletion(ctx, log, pd, oci)
	if err != nil {
		log.Error(err, "DryRun: unable to read the ResourceSet of the OCIRepository")
		return
	}
	if plan.keep {
		return
	}
	would(sourcev1.OCIRepositoryKind, oci)
	for _, p := range plan.providers {
		would(resourceSetInputProviderKind, p)
		log.Info(fmt.Sprintf("DryRun: would delete %s %s/%s", resourceSetInputProviderKind, p.GetNamespace(), p.GetName()))
	}
	if plan.resourceSet != nil {
		would(plan.resourceSet.GetKind(), plan.resourceSet)
		log.Info(fmt.Sprintf("DryRun: would delete ResourceSet %s/%s", plan.resourceSet.GetNamespace(), plan.resourceSet.GetName()))
	}
}
