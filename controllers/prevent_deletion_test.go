package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	gsapplication "github.com/giantswarm/apiextensions-application/api/v1alpha1"
	"github.com/giantswarm/k8smetadata/pkg/label"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const (
	keepFinalizer = "test.giantswarm.io/keep"

	testName           = "test"
	testNamespace      = "default"
	testKustomization  = "flux"
	testVintageVersion = "5.1.1"
	testChart          = "test-chart"
	testTrue           = "true"
	testOther          = "other"
)

var (
	awsClusterGVK          = schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta2", Kind: "AWSCluster"}
	kubeadmControlPlaneGVK = schema.GroupVersionKind{Group: "controlplane.cluster.x-k8s.io", Version: "v1beta2", Kind: "KubeadmControlPlane"}
)

func init() {
	fakeScheme.AddKnownTypeWithName(awsClusterGVK, &unstructured.Unstructured{})
	fakeScheme.AddKnownTypeWithName(awsClusterGVK.GroupVersion().WithKind("AWSClusterList"), &unstructured.UnstructuredList{})
	fakeScheme.AddKnownTypeWithName(resourceSetGVK, &unstructured.Unstructured{})
	fakeScheme.AddKnownTypeWithName(resourceSetListGVK, &unstructured.UnstructuredList{})
	fakeScheme.AddKnownTypeWithName(resourceSetInputProviderGVK, &unstructured.Unstructured{})
	fakeScheme.AddKnownTypeWithName(resourceSetInputProviderGVK.GroupVersion().WithKind("ResourceSetInputProviderList"), &unstructured.UnstructuredList{})
}

// newKyvernoClient returns a fake client that refuses to delete any object carrying the
// prevent-deletion label, like the block-resource-deletion-if-has-prevent-deletion-label
// Kyverno policy does on management clusters. The API server runs admission for each
// object of a deletecollection: it deletes the objects admission allows and fails on
// the ones it refuses, and so does DeleteAllOf here.
func newKyvernoClient(objs ...ctrlclient.Object) ctrlclient.WithWatch {
	return newKyvernoClientWithPatch(nil, objs...)
}

// newKyvernoClientWithPatch is newKyvernoClient whose patches go through patch, when set.
func newKyvernoClientWithPatch(patch func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, p ctrlclient.Patch, opts ...ctrlclient.PatchOption) error, objs ...ctrlclient.Object) ctrlclient.WithWatch {
	// the default versions let RESTMapping resolve a group and kind without a version,
	// as the API server's discovery-backed mapper does
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{awsClusterGVK.GroupVersion(), kubeadmControlPlaneGVK.GroupVersion()})
	mapper.Add(awsClusterGVK, meta.RESTScopeNamespace)
	mapper.Add(kubeadmControlPlaneGVK, meta.RESTScopeNamespace)

	return fake.NewClientBuilder().
		WithScheme(fakeScheme).
		WithRESTMapper(mapper).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: patch,
			Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
				live, ok := obj.DeepCopyObject().(ctrlclient.Object)
				if ok && c.Get(ctx, ctrlclient.ObjectKeyFromObject(obj), live) == nil {
					if _, labelled := live.GetLabels()[label.PreventDeletion]; labelled {
						return denied(obj)
					}
				}
				return c.Delete(ctx, obj, opts...)
			},
			DeleteAllOf: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteAllOfOption) error {
				o := &ctrlclient.DeleteAllOfOptions{}
				o.ApplyOptions(opts)
				var list corev1.ConfigMapList
				if err := c.List(ctx, &list, &o.ListOptions); err != nil {
					return err
				}
				var refused error
				for i := range list.Items {
					item := &list.Items[i]
					if _, labelled := item.Labels[label.PreventDeletion]; labelled {
						refused = denied(item)
						continue
					}
					if err := c.Delete(ctx, item); err != nil && !apierrors.IsNotFound(err) {
						return err
					}
				}
				return refused
			},
		}).
		Build()
}

func denied(obj ctrlclient.Object) error {
	return apierrors.NewForbidden(schema.GroupResource{}, obj.GetName(),
		errors.New("Remove the `giantswarm.io/prevent-deletion` label from this resource before deleting it."))
}

type reconcileOptions struct {
	dryRun bool
	// switchOff turns --clear-prevent-deletion off
	switchOff bool
	// apiReader, when set, is the uncached reader; the client is used otherwise
	apiReader ctrlclient.Reader
}

type reconcileResult struct {
	err          error
	requeueAfter time.Duration
	events       []string
	logs         []string
}

// reconcileOnce runs one reconcile of cluster with --clear-prevent-deletion on, unless
// opts say otherwise, and returns its error, events and log lines.
func reconcileOnce(c ctrlclient.Client, cluster *capi.Cluster, opts reconcileOptions) reconcileResult {
	var res reconcileResult
	recorder := record.NewFakeRecorder(20)
	r := &ClusterReconciler{
		Client: c,
		Scheme: fakeScheme,
		Log: funcr.New(func(prefix, args string) {
			res.logs = append(res.logs, args)
		}, funcr.Options{}),
		recorder:             recorder,
		DryRun:               opts.dryRun,
		ClearPreventDeletion: !opts.switchOff,
		APIReader:            opts.apiReader,
	}
	var result ctrl.Result
	result, res.err = r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(cluster)})
	res.requeueAfter = result.RequeueAfter
	for drained := false; !drained; {
		select {
		case e := <-recorder.Events:
			res.events = append(res.events, e)
		default:
			drained = true
		}
	}
	return res
}

func reconcileWith(t *testing.T, c ctrlclient.Client, cluster *capi.Cluster, dryRun bool) reconcileResult {
	t.Helper()
	res := reconcileOnce(c, cluster, reconcileOptions{dryRun: dryRun})
	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	return res
}

func countContaining(lines []string, parts ...string) int {
	n := 0
	for _, l := range lines {
		all := true
		for _, p := range parts {
			if !strings.Contains(l, p) {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

// deleted reports whether obj is gone or has a deletion timestamp.
func deleted(t *testing.T, c ctrlclient.Client, obj ctrlclient.Object) bool {
	t.Helper()
	got, _ := obj.DeepCopyObject().(ctrlclient.Object)
	if err := c.Get(context.TODO(), ctrlclient.ObjectKeyFromObject(obj), got); err != nil {
		if apierrors.IsNotFound(err) {
			return true
		}
		t.Fatalf("unable to get %s: %v", obj.GetName(), err)
	}
	return got.GetDeletionTimestamp() != nil
}

func hasPreventDeletion(t *testing.T, c ctrlclient.Client, obj ctrlclient.Object) bool {
	t.Helper()
	got, _ := obj.DeepCopyObject().(ctrlclient.Object)
	if err := c.Get(context.TODO(), ctrlclient.ObjectKeyFromObject(obj), got); err != nil {
		t.Fatalf("unable to get %s: %v", obj.GetName(), err)
	}
	_, ok := got.GetLabels()[label.PreventDeletion]
	return ok
}

func protected(extra map[string]string) map[string]string {
	l := map[string]string{label.PreventDeletion: testTrue}
	for k, v := range extra {
		l[k] = v
	}
	return l
}

// protectedCluster is a CAPI cluster past its TTL, rendered by the HelmRelease
// default/test, as `kubectl gs template cluster` generates it since v7.0.0.
func protectedCluster() *capi.Cluster {
	return &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testName,
			Namespace:         testNamespace,
			CreationTimestamp: metav1.Time{Time: time.Now().Add(-defaultTTL)},
			Labels: protected(map[string]string{
				fluxHelmReleaseNameLabel:      testName,
				fluxHelmReleaseNamespaceLabel: testNamespace,
			}),
			Finalizers: []string{keepFinalizer},
		},
	}
}

func protectedHelmRelease(extraLabels map[string]string) *helmv2.HelmRelease {
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testName,
			Namespace:  testNamespace,
			Labels:     protected(extraLabels),
			Finalizers: []string{keepFinalizer},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{Kind: sourcev1.OCIRepositoryKind, Name: testChart},
		},
	}
}

func protectedOCIRepository(extraLabels map[string]string) *sourcev1.OCIRepository {
	return &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testChart,
			Namespace:  testNamespace,
			Labels:     protected(extraLabels),
			Finalizers: []string{keepFinalizer},
		},
	}
}

func protectedUserConfig() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-userconfig",
			Namespace: testNamespace,
			Labels:    protected(map[string]string{label.Cluster: testName}),
		},
	}
}

func resourceSet(name string, labels map[string]string, providers ...string) *unstructured.Unstructured {
	rs := &unstructured.Unstructured{}
	rs.SetGroupVersionKind(resourceSetGVK)
	rs.SetName(name)
	rs.SetNamespace(testNamespace)
	rs.SetLabels(labels)
	rs.SetFinalizers([]string{keepFinalizer})
	var inputsFrom []any
	for _, p := range providers {
		inputsFrom = append(inputsFrom, map[string]any{
			"apiVersion": fluxOperatorGroupVersion.String(),
			refKindKey:   resourceSetInputProviderKind,
			refNameKey:   p,
		})
	}
	if inputsFrom != nil {
		_ = unstructured.SetNestedSlice(rs.Object, inputsFrom, "spec", "inputsFrom")
	}
	_ = unstructured.SetNestedSlice(rs.Object, []any{
		map[string]any{"id": testNamespace + "_" + testChart + "_source.toolkit.fluxcd.io_OCIRepository", "v": "v1"},
	}, "status", "inventory", "entries")
	return rs
}

func inputProvider(name string, labels map[string]string) *unstructured.Unstructured {
	rsip := &unstructured.Unstructured{}
	rsip.SetGroupVersionKind(resourceSetInputProviderGVK)
	rsip.SetName(name)
	rsip.SetNamespace(testNamespace)
	rsip.SetLabels(labels)
	rsip.SetFinalizers([]string{keepFinalizer})
	return rsip
}

var resourceSetOwner = map[string]string{
	resourceSetNameLabel:      testName,
	resourceSetNamespaceLabel: testNamespace,
}

func TestPreventDeletionHelmReleaseClusterIsDeleted(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(map[string]string{label.Cluster: testName})
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, oci, cm)

	reconcileWith(t, c, cluster, false)

	if hasPreventDeletion(t, c, cluster) {
		t.Error("expected the label to be removed from the Cluster, so the Helm uninstall can delete it")
	}
	if !deleted(t, c, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
	if !deleted(t, c, oci) {
		t.Error("expected the OCIRepository to be deleted")
	}
	if !deleted(t, c, cm) {
		t.Error("expected the user config ConfigMap to be deleted")
	}
	annotations := get(t, c, cluster).GetAnnotations()
	if _, ok := annotations[deletedByCleanerAnnotation]; !ok {
		t.Errorf("expected the Cluster to carry %s", deletedByCleanerAnnotation)
	}
	if got := annotations[ociRepositoryAnnotation]; got != testNamespace+"/"+testChart {
		t.Errorf("expected %s to record the OCIRepository, got %q", ociRepositoryAnnotation, got)
	}
}

func TestPreventDeletionAppClusterIsDeleted(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = protected(nil)
	cluster.Annotations = map[string]string{
		helmReleaseNameAnnotation:      testName,
		helmReleaseNamespaceAnnotation: testNamespace,
	}
	app := &gsapplication.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:       testName,
			Namespace:  testNamespace,
			Labels:     protected(nil),
			Finalizers: []string{keepFinalizer},
		},
	}
	c := newKyvernoClient(cluster, app)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, app) {
		t.Error("expected the App to be deleted")
	}
	if hasPreventDeletion(t, c, cluster) {
		t.Error("expected the label to be removed from the Cluster")
	}
}

func TestPreventDeletionVintageClusterIsDeleted(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = protected(map[string]string{clusterOperatorVersion: testVintageVersion})
	c := newKyvernoClient(cluster)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, cluster) {
		t.Error("expected the vintage Cluster to be deleted")
	}
}

func TestPreventDeletionGitOpsHelmReleaseIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(map[string]string{fluxLabel: testKustomization})
	oci := protectedOCIRepository(nil)
	c := newKyvernoClient(cluster, hr, oci)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || deleted(t, c, oci) {
		t.Error("expected the GitOps-managed release to be kept")
	}
	for _, obj := range []ctrlclient.Object{cluster, hr, oci} {
		if !hasPreventDeletion(t, c, obj) {
			t.Errorf("expected %T to keep its prevent-deletion label", obj)
		}
	}
}

func TestPreventDeletionKeepUntilIsKept(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels[keepUntil] = "2099-12-01"
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) || !hasPreventDeletion(t, c, hr) {
		t.Error("expected a cluster with keep-until to be left untouched")
	}
}

func TestPreventDeletionDryRunPatchesNothing(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, oci, cm)

	reconcileWith(t, c, cluster, true)

	for _, obj := range []ctrlclient.Object{cluster, hr, oci, cm} {
		if deleted(t, c, obj) || !hasPreventDeletion(t, c, obj) {
			t.Errorf("expected dry run to leave %T untouched", obj)
		}
	}
}

func TestPreventDeletionResourceSetIsDeleted(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, protected(nil), testName)
	rsip := inputProvider(testName, protected(nil))
	c := newKyvernoClient(cluster, hr, oci, rs, rsip)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, rs) {
		t.Error("expected the ResourceSet to be deleted")
	}
	if !deleted(t, c, rsip) {
		t.Error("expected the ResourceSetInputProvider to be deleted")
	}
	if !deleted(t, c, oci) {
		t.Error("expected the OCIRepository to be deleted")
	}
}

func TestPreventDeletionGitOpsResourceSetIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, protected(map[string]string{fluxLabel: testKustomization}), testName)
	rsip := inputProvider(testName, protected(nil))
	c := newKyvernoClient(cluster, hr, oci, rs, rsip)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
	for _, obj := range []ctrlclient.Object{oci, rs, rsip} {
		if deleted(t, c, obj) || !hasPreventDeletion(t, c, obj) {
			t.Errorf("expected %s of a GitOps-managed ResourceSet to be kept, with its label", obj.GetObjectKind().GroupVersionKind().Kind)
		}
	}
}

func TestPreventDeletionSharedInputProviderIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, protected(nil), "shared")
	other := resourceSet(testOther, protected(nil), "shared")
	rsip := inputProvider("shared", protected(nil))
	c := newKyvernoClient(cluster, hr, oci, rs, other, rsip)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, rs) {
		t.Error("expected the ResourceSet to be deleted")
	}
	if deleted(t, c, rsip) || !hasPreventDeletion(t, c, rsip) {
		t.Error("expected the ResourceSetInputProvider read by another ResourceSet to be kept, with its label")
	}
	if deleted(t, c, other) {
		t.Error("expected the other ResourceSet to be kept")
	}
}

func TestPreventDeletionSwitchOffKeepsLabels(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	c := newKyvernoClient(cluster, hr, oci)

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Errorf("expected the cluster to be skipped without an error, got %v", res.err)
	}
	for _, obj := range []ctrlclient.Object{cluster, hr, oci} {
		if deleted(t, c, obj) || !hasPreventDeletion(t, c, obj) {
			t.Errorf("expected %T to be left untouched with the switch off", obj)
		}
	}
	if n := countContaining(res.events, "PreventDeletionLabelRemoved"); n != 0 {
		t.Errorf("expected no PreventDeletionLabelRemoved events, got %d", n)
	}
}

func TestPreventDeletionOldClusterIsKept(t *testing.T) {
	cluster := protectedCluster()
	cluster.CreationTimestamp = metav1.Time{Time: time.Now().Add(-8 * 24 * time.Hour)}
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) || !hasPreventDeletion(t, c, hr) {
		t.Error("expected a cluster older than 7 days without keep-until to be left untouched")
	}
}

func TestPreventDeletionIgnoreAnnotationIsKept(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{ignoreClusterDeletion: testTrue}
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) || !hasPreventDeletion(t, c, hr) {
		t.Error("expected a cluster with the ignore annotation to be left untouched")
	}
}

func TestPreventDeletionRemovalIsRecorded(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, oci, cm)
	before := clearedCount(t)

	res := reconcileWith(t, c, cluster, false)

	for _, kind := range []string{clusterKind, helmv2.HelmReleaseKind, sourcev1.OCIRepositoryKind, configMapKind} {
		if countContaining(res.events, "PreventDeletionLabelRemoved", "from "+kind+" ") != 1 {
			t.Errorf("expected one PreventDeletionLabelRemoved event for the %s, got events %v", kind, res.events)
		}
	}
	if got := clearedCount(t) - before; got != 4 {
		t.Errorf("expected prevent_deletion_cleared_total to grow by 4, grew by %v", got)
	}
}

func TestPreventDeletionWarningMentionsKeepUntil(t *testing.T) {
	for _, tc := range []struct {
		name      string
		switchOff bool
		mentioned bool
	}{
		{name: "switch on", mentioned: true},
		{name: "switch off", switchOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			cluster.CreationTimestamp = metav1.Time{Time: time.Now().Add(-eventDefaultTTL)}
			c := newKyvernoClient(cluster)

			res := reconcileOnce(c, cluster, reconcileOptions{switchOff: tc.switchOff})
			if res.err != nil {
				t.Fatal(res.err)
			}

			if countContaining(res.events, "ClusterMarkedForDeletion") != 1 {
				t.Fatalf("expected one ClusterMarkedForDeletion event, got %v", res.events)
			}
			if got := countContaining(res.events, "ClusterMarkedForDeletion", keepUntil) == 1; got != tc.mentioned {
				t.Errorf("expected keep-until mentioned in the warning: %v, got events %v", tc.mentioned, res.events)
			}
		})
	}
}

func TestPreventDeletionDryRunLogsWhatWouldBeRemoved(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	c := newKyvernoClient(cluster, hr, oci)

	res := reconcileWith(t, c, cluster, true)

	for _, kind := range []string{clusterKind, helmv2.HelmReleaseKind, sourcev1.OCIRepositoryKind} {
		if countContaining(res.logs, "DryRun: would remove label", "from "+kind+" ") != 1 {
			t.Errorf("expected a dry-run log line for the %s, got logs %v", kind, res.logs)
		}
	}
}

func clearedCount(t *testing.T) float64 {
	t.Helper()
	return counterValue(t, PreventDeletionClearedTotal)
}

func withInfrastructure(cluster *capi.Cluster) *capi.Cluster {
	cluster.Spec.InfrastructureRef = capi.ContractVersionedObjectReference{
		APIGroup: awsClusterGVK.Group, Kind: awsClusterGVK.Kind, Name: testName,
	}
	// points at an object that does not exist: it is skipped
	cluster.Spec.ControlPlaneRef = capi.ContractVersionedObjectReference{
		APIGroup: kubeadmControlPlaneGVK.Group, Kind: kubeadmControlPlaneGVK.Kind, Name: testName,
	}
	return cluster
}

func protectedAWSCluster() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(awsClusterGVK)
	obj.SetName(testName)
	obj.SetNamespace(testNamespace)
	obj.SetLabels(protected(nil))
	return obj
}

func TestPreventDeletionInfrastructureObjectIsCleared(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	aws := protectedAWSCluster()
	c := newKyvernoClient(cluster, hr, aws)

	res := reconcileWith(t, c, cluster, false)

	if hasPreventDeletionLabel(get(t, c, aws)) {
		t.Error("expected the label to be removed from the AWSCluster, so CAPI can delete it")
	}
	if !deleted(t, c, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
	if countContaining(res.events, "PreventDeletionLabelRemoved", "from AWSCluster ") != 1 {
		t.Errorf("expected a PreventDeletionLabelRemoved event for the AWSCluster, got %v", res.events)
	}
}

func TestPreventDeletionGitOpsConfigMapIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	userConfig := protectedUserConfig()
	gitops := protectedUserConfig()
	gitops.Name = "test-gitops"
	gitops.Labels[fluxLabel] = testKustomization
	c := newKyvernoClient(cluster, hr, userConfig, gitops)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, userConfig) {
		t.Error("expected the user config ConfigMap to be deleted")
	}
	if deleted(t, c, gitops) || !hasPreventDeletion(t, c, gitops) {
		t.Error("expected the GitOps-managed ConfigMap to be kept, with its label")
	}
}

func TestPreventDeletionSuspendedHelmReleaseIsKept(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	hr.Spec.Suspend = true
	aws := protectedAWSCluster()
	c := newKyvernoClient(cluster, hr, aws)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) {
		t.Error("expected the suspended HelmRelease to be kept: deleting it would not uninstall the cluster")
	}
	for _, obj := range []ctrlclient.Object{cluster, hr, aws} {
		if !hasPreventDeletion(t, c, obj) {
			t.Errorf("expected %s to keep its label", obj.GetName())
		}
	}
}

func TestPreventDeletionAlreadyDeletingRetriesLeftovers(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, oci, cm)
	succeeded := counterValue(t, SuccessTotal)

	res := reconcileWith(t, c, cluster, false)

	if hasPreventDeletion(t, c, cluster) {
		t.Error("expected the label to be removed from the Cluster again, in case it was put back")
	}
	if !deleted(t, c, oci) || !deleted(t, c, cm) {
		t.Error("expected the OCIRepository and ConfigMap an earlier reconcile left behind to be deleted")
	}
	if got := counterValue(t, SuccessTotal) - succeeded; got != 0 {
		t.Errorf("expected deletion_succeeded_total not to grow, grew by %v", got)
	}
	if res.requeueAfter == 0 {
		t.Error("expected a requeue until the uninstall deletes the Cluster CR")
	}
}

func TestPreventDeletionConfigMapFailureIsRetried(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, hr, cm)
	failed := false
	c := interceptor.NewClient(store, interceptor.Funcs{
		DeleteAllOf: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteAllOfOption) error {
			if !failed {
				failed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.DeleteAllOf(ctx, obj, opts...)
		},
	})

	succeeded := counterValue(t, SuccessTotal)
	if res := reconcileOnce(c, cluster, reconcileOptions{}); res.err == nil {
		t.Fatal("expected the first reconcile to fail on the ConfigMaps")
	}
	if !deleted(t, c, hr) || deleted(t, c, cm) {
		t.Fatal("expected the HelmRelease deleted and the ConfigMap left by the first reconcile")
	}
	if res := reconcileOnce(c, cluster, reconcileOptions{}); res.err != nil {
		t.Fatal(res.err)
	}

	if !deleted(t, c, cm) {
		t.Error("expected the next reconcile to delete the ConfigMap")
	}
	if got := counterValue(t, SuccessTotal) - succeeded; got != 1 {
		t.Errorf("expected deletion_succeeded_total to grow by 1, grew by %v", got)
	}
}

// markedAt is a deletedByCleanerAnnotation value an hour ago.
func markedAt() string {
	return time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
}

func markedDeletingCluster() *capi.Cluster {
	cluster := withInfrastructure(protectedCluster())
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	return cluster
}

func TestPreventDeletionDeletingClusterIsFinished(t *testing.T) {
	cluster := markedDeletingCluster()
	aws := protectedAWSCluster()
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, aws, cm)
	pending := counterValue(t, PendingTotal)

	res := reconcileWith(t, c, cluster, false)

	if hasPreventDeletionLabel(get(t, c, aws)) {
		t.Error("expected the label to be removed from the AWSCluster of a cluster the cleaner is deleting")
	}
	if got := counterValue(t, PendingTotal) - pending; got != 0 {
		t.Errorf("expected deletion_pending_total not to grow on the cleaner's own retries, grew by %v", got)
	}
	if !deleted(t, c, cm) {
		t.Error("expected the ConfigMap of a cluster the cleaner is deleting to be deleted")
	}
	if res.requeueAfter != time.Minute {
		t.Errorf("expected a requeue every minute until the Cluster CR is gone, got %v", res.requeueAfter)
	}
}

func TestPreventDeletionDeletingClusterNotMarkedIsLeftAlone(t *testing.T) {
	cluster := markedDeletingCluster()
	cluster.Annotations = nil
	aws := protectedAWSCluster()
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, aws, cm)

	res := reconcileWith(t, c, cluster, false)

	if !hasPreventDeletionLabel(get(t, c, aws)) || deleted(t, c, cm) {
		t.Error("expected a cluster someone else is deleting to be left alone")
	}
	if res.requeueAfter != 0 {
		t.Error("expected no requeue for a cluster someone else is deleting")
	}
}

func TestPreventDeletionSwitchOffSkipsInfrastructureLookups(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	store := newKyvernoClient(cluster, hr)
	c := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return apierrors.NewForbidden(schema.GroupResource{}, key.Name, errors.New("not in the ClusterRole"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Errorf("expected no lookup of the infrastructure objects with the switch off, got %v", res.err)
	}
	if !deleted(t, c, hr) {
		t.Error("expected the unlabelled HelmRelease to be deleted with the switch off")
	}
}

func TestPreventDeletionSwitchOffLabelledClusterKeepsRelease(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	c := newKyvernoClient(cluster, hr)

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Fatal(res.err)
	}
	if deleted(t, c, hr) {
		t.Error("expected the HelmRelease of a labelled Cluster to be kept: its uninstall would stop half way")
	}
}

func TestPreventDeletionSwitchOffLeavesLabelledConfigMaps(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	labelled := protectedUserConfig()
	unlabelled := protectedUserConfig()
	unlabelled.Name = "test-other"
	unlabelled.Labels = map[string]string{label.Cluster: testName}
	c := newKyvernoClient(cluster, hr, labelled, unlabelled)

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Fatalf("expected labelled ConfigMaps to be left out of the delete, got %v", res.err)
	}
	if !deleted(t, c, hr) || !deleted(t, c, unlabelled) {
		t.Error("expected the HelmRelease and the unlabelled ConfigMap to be deleted")
	}
	if deleted(t, c, labelled) || !hasPreventDeletion(t, c, labelled) {
		t.Error("expected the labelled ConfigMap to be kept, with its label, while the switch is off")
	}
}

func TestPreventDeletionManagementClusterNamespaceIsKept(t *testing.T) {
	cluster := protectedCluster()
	cluster.Namespace = managementClusterNamespace
	cluster.Labels[fluxHelmReleaseNamespaceLabel] = managementClusterNamespace
	hr := protectedHelmRelease(nil)
	hr.Namespace = managementClusterNamespace
	c := newKyvernoClient(cluster, hr)

	res := reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) || !hasPreventDeletion(t, c, hr) {
		t.Errorf("expected a labelled cluster in %s to be left untouched", managementClusterNamespace)
	}
	if n := countContaining(res.events, "PreventDeletionLabelRemoved"); n != 0 {
		t.Errorf("expected no PreventDeletionLabelRemoved events, got %d", n)
	}
}

func TestPreventDeletionResourceSetRenderingMoreIsKept(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(rs *unstructured.Unstructured)
	}{
		{name: "other inventory entries", setup: func(rs *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(rs.Object, []any{
				map[string]any{"id": "default_test-chart_source.toolkit.fluxcd.io_OCIRepository", "v": "v1"},
				map[string]any{"id": "default_other-chart_source.toolkit.fluxcd.io_OCIRepository", "v": "v1"},
			}, "status", "inventory", "entries")
		}},
		{name: "no inventory", setup: func(rs *unstructured.Unstructured) {
			unstructured.RemoveNestedField(rs.Object, "status")
		}},
		{name: "rendered by a parent ResourceSet", setup: func(rs *unstructured.Unstructured) {
			labels := rs.GetLabels()
			labels[resourceSetNameLabel] = "parent"
			labels[resourceSetNamespaceLabel] = testNamespace
			rs.SetLabels(labels)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			hr := protectedHelmRelease(nil)
			oci := protectedOCIRepository(resourceSetOwner)
			rs := resourceSet(testName, protected(nil), testName)
			tc.setup(rs)
			c := newKyvernoClient(cluster, hr, oci, rs)

			reconcileWith(t, c, cluster, false)

			if !deleted(t, c, hr) {
				t.Error("expected the HelmRelease to be deleted")
			}
			if deleted(t, c, rs) || deleted(t, c, oci) {
				t.Error("expected the ResourceSet and its OCIRepository to be kept")
			}
		})
	}
}

func TestPreventDeletionStaleCacheRecordsNothing(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	store := newKyvernoClient(cluster, hr)
	// the cache still shows the label the server no longer has
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				obj.SetLabels(protected(nil))
			}
			return nil
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})
	if res.err != nil {
		t.Fatal(res.err)
	}

	if countContaining(res.events, "PreventDeletionLabelRemoved", "from HelmRelease ") != 0 {
		t.Errorf("expected no removal recorded for a label the server no longer has, got %v", res.events)
	}
	if !deleted(t, store, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
}

func TestPreventDeletionGitOpsInfrastructureIsKept(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	aws := protectedAWSCluster()
	aws.SetLabels(protected(map[string]string{fluxLabel: testKustomization}))
	c := newKyvernoClient(cluster, hr, aws)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) || !hasPreventDeletionLabel(get(t, c, aws)) {
		t.Error("expected a cluster with a GitOps-managed infrastructure object to be left untouched")
	}
}

func TestPreventDeletionDryRunReportsResourceSet(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, nil, testName)
	rsip := inputProvider(testName, nil)
	c := newKyvernoClient(cluster, hr, oci, rs, rsip)

	res := reconcileWith(t, c, cluster, true)

	for _, kind := range []string{"ResourceSet", resourceSetInputProviderKind} {
		if countContaining(res.logs, "DryRun: would delete "+kind+" ") != 1 {
			t.Errorf("expected a dry-run line for deleting the %s, got logs %v", kind, res.logs)
		}
	}
	for _, obj := range []ctrlclient.Object{hr, oci, rs, rsip} {
		if deleted(t, c, obj) {
			t.Errorf("expected dry run to delete nothing, %s was deleted", obj.GetName())
		}
	}
}

func TestPreventDeletionSwitchOffKeepsResourceSet(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = map[string]string{
		fluxHelmReleaseNameLabel:      testName,
		fluxHelmReleaseNamespaceLabel: testNamespace,
	}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	// only the OCIRepository carries the label: deleting the unlabelled ResourceSet and
	// provider would work, and leave the OCIRepository behind without them
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, nil, testName)
	rsip := inputProvider(testName, nil)
	c := newKyvernoClient(cluster, hr, oci, rs, rsip)
	failures := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})
	if res.err != nil {
		t.Fatal(res.err)
	}

	if !deleted(t, c, hr) {
		t.Error("expected the unlabelled HelmRelease to be deleted")
	}
	if got := counterValue(t, ErrorsTotal) - failures; got != 0 {
		t.Errorf("expected the labelled OCIRepository to be left out, not refused, deletion_errors_total grew by %v", got)
	}
	for _, obj := range []ctrlclient.Object{oci, rs, rsip} {
		if deleted(t, c, obj) {
			t.Errorf("expected %s %s to be kept while the switch is off", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())
		}
	}
	if !hasPreventDeletion(t, c, oci) {
		t.Error("expected the OCIRepository to keep its label while the switch is off")
	}
}

func TestPreventDeletionProviderMaybeReadElsewhereIsKept(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec map[string]any
	}{
		{name: "by name without kind", spec: map[string]any{
			"inputsFrom": []any{map[string]any{refNameKey: testName}},
		}},
		{name: "by selector", spec: map[string]any{
			"inputsFrom": []any{map[string]any{
				refKindKey: resourceSetInputProviderKind,
				"selector": map[string]any{"matchLabels": map[string]any{"app": testName}},
			}},
		}},
		{name: "in dependsOn", spec: map[string]any{
			"dependsOn": []any{map[string]any{
				"apiVersion": fluxOperatorGroupVersion.String(),
				refKindKey:   resourceSetInputProviderKind,
				refNameKey:   testName,
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			hr := protectedHelmRelease(nil)
			oci := protectedOCIRepository(resourceSetOwner)
			rs := resourceSet(testName, protected(nil), testName)
			other := resourceSet(testOther, nil)
			_ = unstructured.SetNestedMap(other.Object, tc.spec, "spec")
			rsip := inputProvider(testName, protected(nil))
			c := newKyvernoClient(cluster, hr, oci, rs, other, rsip)

			reconcileWith(t, c, cluster, false)

			if !deleted(t, c, rs) {
				t.Error("expected the ResourceSet to be deleted")
			}
			if deleted(t, c, rsip) || !hasPreventDeletion(t, c, rsip) {
				t.Error("expected the ResourceSetInputProvider another ResourceSet may read to be kept, with its label")
			}
		})
	}
}

func TestPreventDeletionPatchFailureDeletesNothing(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	failClusterPatch := func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, p ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
		if _, ok := obj.(*capi.Cluster); ok {
			return apierrors.NewInternalError(errors.New("patch failed"))
		}
		return c.Patch(ctx, obj, p, opts...)
	}
	c := newKyvernoClientWithPatch(failClusterPatch, cluster, hr)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err == nil {
		t.Error("expected the reconcile to fail when the Cluster's label cannot be removed")
	}
	if deleted(t, c, hr) || !hasPreventDeletion(t, c, hr) {
		t.Error("expected the HelmRelease to be kept, with its label, when the Cluster's label cannot be removed")
	}
}

func TestPreventDeletionDryRunSkipsKeptObjects(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(map[string]string{fluxLabel: testKustomization})
	cm := protectedUserConfig()
	aws := protectedAWSCluster()
	c := newKyvernoClient(cluster, hr, oci, cm, aws)

	res := reconcileWith(t, c, cluster, true)

	for _, kind := range []string{clusterKind, awsClusterGVK.Kind, helmv2.HelmReleaseKind, configMapKind} {
		if countContaining(res.logs, "DryRun: would remove label", "from "+kind+" ") != 1 {
			t.Errorf("expected a dry-run log line for the %s, got logs %v", kind, res.logs)
		}
	}
	if countContaining(res.logs, "DryRun: would remove label", "from "+sourcev1.OCIRepositoryKind+" ") != 0 {
		t.Errorf("expected no dry-run log line for the GitOps-managed OCIRepository, got logs %v", res.logs)
	}
}

func get(t *testing.T, c ctrlclient.Client, obj ctrlclient.Object) ctrlclient.Object {
	t.Helper()
	got, _ := obj.DeepCopyObject().(ctrlclient.Object)
	if err := c.Get(context.TODO(), ctrlclient.ObjectKeyFromObject(obj), got); err != nil {
		t.Fatalf("unable to get %s: %v", obj.GetName(), err)
	}
	return got
}

func counterValue(t *testing.T, vec *prometheus.CounterVec) float64 {
	t.Helper()
	m := &dto.Metric{}
	if err := vec.WithLabelValues(testName, testNamespace).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestPreventDeletionConfigMapsAreListedUncached(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, hr, cm)
	// the manager's client lists from the cache: listing ConfigMaps through it would make
	// the cache hold every ConfigMap on the management cluster
	cached := interceptor.NewClient(store, interceptor.Funcs{
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			if _, ok := list.(*corev1.ConfigMapList); ok {
				t.Error("ConfigMaps were listed through the cached client")
			}
			return c.List(ctx, list, opts...)
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})
	if res.err != nil {
		t.Fatal(res.err)
	}

	if !deleted(t, store, cm) {
		t.Error("expected the user config ConfigMap to be deleted")
	}
}

// withoutUnstructuredReads returns c, refusing reads of unstructured objects (the
// infrastructure, control plane and flux-operator kinds) with err.
func withoutUnstructuredReads(c ctrlclient.WithWatch, err error) ctrlclient.WithWatch {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			if _, ok := list.(*unstructured.UnstructuredList); ok {
				return err
			}
			return c.List(ctx, list, opts...)
		},
	})
}

func forbidden() error {
	return apierrors.NewForbidden(schema.GroupResource{}, testName, errors.New("not in the ClusterRole"))
}

func TestPreventDeletionSwitchOffLeavesResourceSetsAlone(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	oci := protectedOCIRepository(nil)
	oci.Labels = resourceSetOwner
	rs := resourceSet(testName, nil, testName)
	rsip := inputProvider(testName, nil)
	c := withoutUnstructuredReads(newKyvernoClient(cluster, hr, oci, rs, rsip), forbidden())

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Fatal(res.err)
	}
	if !deleted(t, c, hr) || !deleted(t, c, oci) {
		t.Error("expected the unlabelled HelmRelease and OCIRepository to be deleted, as before the switch existed")
	}
	if countContaining(res.logs, "ResourceSet") != 0 {
		t.Errorf("expected no ResourceSet handling with the switch off, got logs %v", res.logs)
	}
}

func TestPreventDeletionForbiddenInfrastructureIsSkipped(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	c := withoutUnstructuredReads(newKyvernoClient(cluster, hr, protectedAWSCluster()), forbidden())

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err != nil {
		t.Fatalf("expected an infrastructure kind the cleaner may not read to be skipped, got %v", res.err)
	}
	if !deleted(t, c, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
}

func TestPreventDeletionOCIRepositoryRetriedAfterReleaseGone(t *testing.T) {
	cluster := markedDeletingCluster()
	cluster.Annotations[ociRepositoryAnnotation] = testNamespace + "/" + testChart
	oci := protectedOCIRepository(nil)
	c := newKyvernoClient(cluster, oci)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, oci) {
		t.Error("expected the recorded OCIRepository to be deleted after its HelmRelease is gone")
	}
}

func TestPreventDeletionProviderFailureIsRetried(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(resourceSetOwner)
	rs := resourceSet(testName, protected(nil), testName)
	rs.SetFinalizers(nil)
	rsip := inputProvider(testName, protected(nil))
	store := newKyvernoClient(cluster, hr, oci, rs, rsip)
	failed := false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == resourceSetInputProviderKind && !failed {
				failed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	for range 2 {
		if res := reconcileOnce(c, get(t, c, cluster).(*capi.Cluster), reconcileOptions{}); res.err != nil {
			t.Fatal(res.err)
		}
	}

	for _, obj := range []ctrlclient.Object{rs, rsip, oci} {
		if !deleted(t, c, obj) {
			t.Errorf("expected %s %s to be deleted by the retry", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())
		}
	}
}

func TestPreventDeletionStaleCacheIsNotCountedTwice(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	store := newKyvernoClient(cluster, hr)
	// the cache has seen neither the release's deletion nor the mark yet
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			switch o := obj.(type) {
			case *helmv2.HelmRelease:
				o.DeletionTimestamp = nil
			case *capi.Cluster:
				o.Annotations = nil
			}
			return nil
		},
	})
	succeeded := counterValue(t, SuccessTotal)

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatal(res.err)
	}
	if got := counterValue(t, SuccessTotal) - succeeded; got != 0 {
		t.Errorf("expected a release the server shows deleting not to be counted again, grew by %v", got)
	}
	if res.requeueAfter == 0 {
		t.Error("expected the cleaner's own deletion to be retried")
	}
}

func TestPreventDeletionReleaseDeleteFailureIsCountedOnce(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	failed := false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok && !failed {
				failed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	succeeded := counterValue(t, SuccessTotal)

	if res := reconcileOnce(c, cluster, reconcileOptions{}); res.err == nil {
		t.Fatal("expected the first reconcile to fail on the HelmRelease")
	}
	if markedByCleaner(get(t, c, cluster).(*capi.Cluster)) {
		t.Error("expected the Cluster not to be marked while its release is not deleted")
	}
	if res := reconcileOnce(c, get(t, c, cluster).(*capi.Cluster), reconcileOptions{}); res.err != nil {
		t.Fatal(res.err)
	}

	if !deleted(t, c, hr) {
		t.Error("expected the next reconcile to delete the HelmRelease")
	}
	if got := counterValue(t, SuccessTotal) - succeeded; got != 1 {
		t.Errorf("expected deletion_succeeded_total to grow by 1, grew by %v", got)
	}
}

func TestPreventDeletionReleaseGoneOnDeleteIsNoError(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	c := interceptor.NewClient(store, interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewNotFound(schema.GroupResource{}, obj.GetName())
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	failures := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err != nil {
		t.Errorf("expected a release already gone not to fail the reconcile, got %v", res.err)
	}
	if got := counterValue(t, ErrorsTotal) - failures; got != 0 {
		t.Errorf("expected no deletion_errors_total for a release already gone, grew by %v", got)
	}
}

func TestPreventDeletionOthersDeletingIsLeftAlone(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	aws := protectedAWSCluster()
	c := newKyvernoClient(cluster, hr, oci, cm, aws)

	res := reconcileWith(t, c, cluster, false)

	if !hasPreventDeletion(t, c, cluster) || !hasPreventDeletionLabel(get(t, c, aws)) {
		t.Error("expected no labels removed for a cluster whose release someone else is deleting")
	}
	if deleted(t, c, oci) || deleted(t, c, cm) {
		t.Error("expected nothing deleted for a cluster whose release someone else is deleting")
	}
	if res.requeueAfter != 0 {
		t.Error("expected no requeue for a cluster whose release someone else is deleting")
	}
}

func TestPreventDeletionFinishKeepsReleaseObjects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(hr *helmv2.HelmRelease)
	}{
		{name: "live release", setup: func(hr *helmv2.HelmRelease) {}},
		{name: "suspended release", setup: func(hr *helmv2.HelmRelease) {
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			hr.Spec.Suspend = true
		}},
		{name: "release a ResourceSet renders", setup: func(hr *helmv2.HelmRelease) {
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			hr.Labels = protected(resourceSetOwner)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := markedDeletingCluster()
			hr := protectedHelmRelease(nil)
			tc.setup(hr)
			oci := protectedOCIRepository(nil)
			cm := protectedUserConfig()
			aws := protectedAWSCluster()
			c := newKyvernoClient(cluster, hr, oci, cm, aws)

			res := reconcileWith(t, c, cluster, false)

			for _, obj := range []ctrlclient.Object{oci, cm} {
				if deleted(t, c, obj) || !hasPreventDeletion(t, c, obj) {
					t.Errorf("expected %s to be left alone", obj.GetName())
				}
			}
			if res.requeueAfter != time.Hour {
				t.Errorf("expected an hourly check while the release must be kept, got %v", res.requeueAfter)
			}
			if !hasPreventDeletionLabel(get(t, c, aws)) {
				t.Error("expected the AWSCluster to keep its label")
			}
		})
	}
}

func TestPreventDeletionGitOpsInfrastructureKeepsLeftoverCluster(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	aws := protectedAWSCluster()
	aws.SetLabels(protected(map[string]string{fluxLabel: testKustomization}))
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, aws, cm)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, cluster) || !hasPreventDeletion(t, c, cluster) || deleted(t, c, cm) || !hasPreventDeletion(t, c, cm) {
		t.Error("expected a cluster with a GitOps-managed infrastructure object to be left alone")
	}
}

func TestPreventDeletionGitOpsInfrastructureSlowsFinish(t *testing.T) {
	cluster := markedDeletingCluster()
	aws := protectedAWSCluster()
	aws.SetLabels(protected(map[string]string{fluxLabel: testKustomization}))
	c := newKyvernoClient(cluster, aws)

	res := reconcileWith(t, c, cluster, false)

	if res.requeueAfter != time.Hour {
		t.Errorf("expected an hourly check while an infrastructure object is GitOps-managed, got %v", res.requeueAfter)
	}
}

func TestPreventDeletionFailedMarkIsRecoveredWhileDeleting(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	store := newKyvernoClient(cluster, hr, oci)
	markFailed, ociFailed := false, false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			data, _ := patch.Data(obj)
			if _, ok := obj.(*capi.Cluster); ok && strings.Contains(string(data), deletedByCleanerAnnotation) && !markFailed {
				markFailed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); ok && !ociFailed {
				ociFailed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	reconcileOnce(c, cluster, reconcileOptions{})
	// the uninstall deletes the Cluster CR before the next pass
	if err := store.Delete(context.TODO(), get(t, c, cluster)); err != nil {
		t.Fatal(err)
	}
	pending := counterValue(t, PendingTotal)

	res := reconcileOnce(c, get(t, c, cluster).(*capi.Cluster), reconcileOptions{})

	marked := get(t, c, cluster).GetAnnotations()[deletedByCleanerAnnotation]
	if want := get(t, c, hr).GetAnnotations()[releaseDeletedByCleanerAnnotation]; marked == "" || marked != want {
		t.Errorf("expected the deleting Cluster to be marked with the release's time %q, got %q", want, marked)
	}
	if !deleted(t, c, oci) {
		t.Error("expected the OCIRepository the first pass left to be retried")
	}
	if got := counterValue(t, PendingTotal) - pending; got != 0 {
		t.Errorf("expected the cleaner's own deletion not to count as pending, grew by %v", got)
	}
	if res.requeueAfter != time.Minute {
		t.Errorf("expected a requeue every minute, got %v", res.requeueAfter)
	}
}

func TestPreventDeletionStaleReleaseAnnotationIsNotAdopted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
	}{
		{name: clusterNotDeleting},
		{name: clusterDeleting, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			if tc.deleting {
				cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			hr := protectedHelmRelease(nil)
			// the cleaner's delete failed hours ago; someone else deletes it now
			hr.Annotations = map[string]string{releaseDeletedByCleanerAnnotation: time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)}
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			oci := protectedOCIRepository(nil)
			c := newKyvernoClient(cluster, hr, oci)

			reconcileWith(t, c, cluster, false)

			if markedByCleaner(get(t, c, cluster).(*capi.Cluster)) || deleted(t, c, oci) {
				t.Error("expected a release someone else deletes long after the cleaner's attempt not to be adopted")
			}
		})
	}
}

func TestPreventDeletionSwitchOffDoesNotPatchRelease(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	store := newKyvernoClient(cluster, hr)
	// with the switch off, the chart grants no patch on HelmReleases
	c := interceptor.NewClient(store, interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return forbidden()
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Fatalf("expected no HelmRelease patch with the switch off, got %v", res.err)
	}
	if !deleted(t, c, hr) {
		t.Error("expected the unlabelled HelmRelease to be deleted")
	}
}

func TestPreventDeletionLeftoverClusterNeedsReleaseGoneOnServer(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, hr, cm)
	// the cache has not seen the release
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if deleted(t, store, cluster) || deleted(t, store, cm) || !hasPreventDeletion(t, store, cm) {
		t.Error("expected nothing deleted while the release exists on the server")
	}
}

func TestPreventDeletionFailedMarkIsRecovered(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	store := newKyvernoClient(cluster, hr, oci)
	markFailed, ociFailed := false, false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			data, _ := patch.Data(obj)
			if _, ok := obj.(*capi.Cluster); ok && strings.Contains(string(data), deletedByCleanerAnnotation) && !markFailed {
				markFailed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		// the OCIRepository is left for the second pass
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if _, ok := obj.(*sourcev1.OCIRepository); ok && !ociFailed {
				ociFailed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	reconcileOnce(c, cluster, reconcileOptions{})
	if markedByCleaner(get(t, c, cluster).(*capi.Cluster)) || deleted(t, c, oci) {
		t.Fatal("expected marking the Cluster and deleting the OCIRepository to fail on the first pass")
	}
	res := reconcileOnce(c, get(t, c, cluster).(*capi.Cluster), reconcileOptions{})

	if !markedByCleaner(get(t, c, cluster).(*capi.Cluster)) {
		t.Error("expected the next pass to mark the Cluster from the release's annotation")
	}
	if !deleted(t, c, oci) {
		t.Error("expected the next pass to retry the OCIRepository")
	}
	if res.requeueAfter == 0 {
		t.Error("expected the cleaner's own deletion to be retried")
	}
}

func TestPreventDeletionMarkedExpiredKeepUntilStops(t *testing.T) {
	cluster := protectedCluster()
	cluster.CreationTimestamp = metav1.Time{Time: time.Now().AddDate(0, 0, -10)}
	cluster.Labels[keepUntil] = time.Now().AddDate(0, 0, -9).Format(keepUntilTimeLayout)
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: time.Now().UTC().Add(-finishDeadline - time.Hour).Format(time.RFC3339)}
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, cm)

	res := reconcileWith(t, c, cluster, false)

	if res.requeueAfter != 0 || deleted(t, c, cm) {
		t.Error("expected the cleaner to stop retrying a deletion marked more than 7 days ago")
	}
}

func TestPreventDeletionFinishStopsAfterDeadline(t *testing.T) {
	cluster := markedDeletingCluster()
	cluster.Annotations[deletedByCleanerAnnotation] = time.Now().UTC().Add(-finishDeadline - time.Hour).Format(time.RFC3339)
	aws := protectedAWSCluster()
	c := newKyvernoClient(cluster, aws)

	res := reconcileWith(t, c, cluster, false)

	if !hasPreventDeletionLabel(get(t, c, aws)) || res.requeueAfter != 0 {
		t.Error("expected the cleaner to stop finishing a deletion marked more than 7 days ago")
	}
}

func TestPreventDeletionOCIRepositoryInOtherNamespaceIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	hr.Spec.ChartRef.Namespace = "flux-giantswarm"
	oci := protectedOCIRepository(nil)
	oci.Namespace = "flux-giantswarm"
	c := newKyvernoClient(cluster, hr, oci)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, hr) {
		t.Error("expected the HelmRelease to be deleted")
	}
	if deleted(t, c, oci) || !hasPreventDeletion(t, c, oci) {
		t.Error("expected an OCIRepository outside the cluster's namespace to be left alone")
	}
}

func TestPreventDeletionKeptAfterMarkIsNotFinished(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*capi.Cluster)
	}{
		{name: "ignore annotation", setup: func(c *capi.Cluster) { c.Annotations[ignoreClusterDeletion] = testTrue }},
		{name: "keep-until", setup: func(c *capi.Cluster) {
			c.Labels[keepUntil] = time.Now().AddDate(0, 0, 3).Format(keepUntilTimeLayout)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := markedDeletingCluster()
			tc.setup(cluster)
			aws := protectedAWSCluster()
			cm := protectedUserConfig()
			c := newKyvernoClient(cluster, aws, cm)

			res := reconcileWith(t, c, cluster, false)

			if !hasPreventDeletionLabel(get(t, c, aws)) || deleted(t, c, cm) {
				t.Error("expected a cluster someone asked to keep to be left alone")
			}
			if res.requeueAfter != 0 {
				t.Error("expected no requeue for a cluster someone asked to keep")
			}
		})
	}
}

func TestPreventDeletionResourceSetHelmReleaseIsKept(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(resourceSetOwner)
	c := newKyvernoClient(cluster, hr)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) {
		t.Error("expected a cluster whose HelmRelease a ResourceSet renders to be left untouched")
	}
}

func TestPreventDeletionLookupErrorIsRetried(t *testing.T) {
	cluster := protectedCluster()
	store := newKyvernoClient(cluster)
	c := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err == nil {
		t.Error("expected a lookup error to be returned, so controller-runtime retries it")
	}
}

func TestPreventDeletionMarkedClusterWithoutReleaseIsFinished(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, cm)

	res := reconcileWith(t, c, cluster, false)

	if !deleted(t, c, cm) {
		t.Error("expected the ConfigMap left behind to be deleted")
	}
	if !deleted(t, c, cluster) || hasPreventDeletion(t, c, cluster) {
		t.Error("expected the Cluster CR the uninstall left to be unlabelled and deleted")
	}
	if res.requeueAfter == 0 {
		t.Error("expected a requeue until the Cluster CR is gone")
	}
}

func TestPreventDeletionWarningInManagementNamespace(t *testing.T) {
	cluster := protectedCluster()
	cluster.Namespace = managementClusterNamespace
	r := &ClusterReconciler{ClearPreventDeletion: true}

	if strings.Contains(r.deletionWarning(cluster), "does not keep it") {
		t.Errorf("expected no claim that the label does not keep a cluster in %s", managementClusterNamespace)
	}
}

func TestPreventDeletionDryRunReportsSkip(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)

	res := reconcileOnce(c, cluster, reconcileOptions{dryRun: true, switchOff: true})

	if countContaining(res.logs, "DryRun: would skip the cluster") != 1 {
		t.Errorf("expected a dry-run line saying the cluster would be skipped, got logs %v", res.logs)
	}
}

func TestPreventDeletionDryRunReportsLeftovers(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	c := newKyvernoClient(cluster, hr, oci, cm)

	res := reconcileWith(t, c, cluster, true)

	for _, kind := range []string{sourcev1.OCIRepositoryKind, configMapKind} {
		if countContaining(res.logs, "DryRun: would remove label", "from "+kind+" ") != 1 {
			t.Errorf("expected a dry-run line for the %s an earlier run left, got logs %v", kind, res.logs)
		}
	}
}

func TestClusterEventFilter(t *testing.T) {
	old := protectedCluster()
	old.Generation = 1
	statusOnly := old.DeepCopy()
	statusOnly.Status.Phase = "Deleting"
	labelled := old.DeepCopy()
	labelled.Labels[keepUntil] = "2026-12-31"
	annotated := old.DeepCopy()
	annotated.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	deleting := old.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deleting.Generation = 2

	filter := clusterEventFilter()
	for name, tc := range map[string]struct {
		updated *capi.Cluster
		want    bool
	}{
		"status only":        {updated: statusOnly, want: false},
		"label change":       {updated: labelled, want: true},
		"annotation change":  {updated: annotated, want: true},
		"deletion timestamp": {updated: deleting, want: true},
	} {
		if got := filter.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: tc.updated}); got != tc.want {
			t.Errorf("%s: expected %v, got %v", name, tc.want, got)
		}
	}
}

const (
	clusterNotDeleting = "Cluster not deleting"
	clusterDeleting    = "Cluster deleting"
)

func ago(d time.Duration) string {
	return time.Now().UTC().Add(-d).Format(time.RFC3339)
}

// releaseDeletedAt is the cluster's HelmRelease, annotated by the cleaner at annotated
// ago and deleting since deleting ago.
func releaseDeletedAt(annotated, deleting time.Duration) *helmv2.HelmRelease {
	hr := protectedHelmRelease(nil)
	hr.Annotations = map[string]string{releaseDeletedByCleanerAnnotation: ago(annotated)}
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-deleting)}
	return hr
}

func TestPreventDeletionRecoveredMarkKeepsAttemptTime(t *testing.T) {
	for _, tc := range []struct {
		name               string
		deleting           bool
		annotated, deleted time.Duration
	}{
		{name: clusterNotDeleting, annotated: 6 * time.Minute, deleted: 5 * time.Minute},
		{name: clusterDeleting, deleting: true, annotated: 6 * time.Minute, deleted: 5 * time.Minute},
		{name: "pod clock ahead of the API server", deleting: true, annotated: 5 * time.Minute, deleted: 6 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			if tc.deleting {
				cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			hr := releaseDeletedAt(tc.annotated, tc.deleted)
			c := newKyvernoClient(cluster, hr)

			reconcileWith(t, c, cluster, false)

			if got, want := get(t, c, cluster).GetAnnotations()[deletedByCleanerAnnotation], hr.Annotations[releaseDeletedByCleanerAnnotation]; got != want {
				t.Errorf("expected the Cluster to be marked with the time of the attempt %q, got %q", want, got)
			}
		})
	}
}

func TestPreventDeletionRecoveryRespectsKeepRules(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(cluster *capi.Cluster, hr *helmv2.HelmRelease)
		opts  reconcileOptions
	}{
		{name: "suspended release", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) { hr.Spec.Suspend = true }},
		{name: "switch off", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) {}, opts: reconcileOptions{switchOff: true}},
		{name: "management cluster namespace", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) {
			cluster.Namespace = managementClusterNamespace
			cluster.Labels[fluxHelmReleaseNamespaceLabel] = managementClusterNamespace
			hr.Namespace = managementClusterNamespace
		}},
		{name: "GitOps-managed Cluster", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) { cluster.Labels[fluxLabel] = testKustomization }},
		{name: "ignore annotation", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) {
			cluster.Annotations = map[string]string{ignoreClusterDeletion: testTrue}
		}},
		{name: "keep-until", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) {
			cluster.Labels[keepUntil] = time.Now().AddDate(0, 0, 3).Format(keepUntilTimeLayout)
		}},
		{name: "live release", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) { hr.DeletionTimestamp = nil }},
		{name: "annotation long after the deletion", setup: func(cluster *capi.Cluster, hr *helmv2.HelmRelease) {
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-time.Hour)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			hr := releaseDeletedAt(time.Minute, 0)
			tc.setup(cluster, hr)
			c := newKyvernoClient(cluster, hr)

			res := reconcileOnce(c, cluster, tc.opts)

			if res.err != nil {
				t.Fatalf("reconcile failed: %v", res.err)
			}
			if markedByCleaner(get(t, c, cluster).(*capi.Cluster)) {
				t.Error("expected the deleting Cluster not to be marked")
			}
		})
	}
}

func TestPreventDeletionRecoveryKeepsServerMark(t *testing.T) {
	cluster := protectedCluster()
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := releaseDeletedAt(time.Minute, 0)
	store := newKyvernoClient(cluster, hr)
	// the cache has not seen the mark
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				obj.SetAnnotations(nil)
			}
			return nil
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if got, want := get(t, store, cluster).GetAnnotations()[deletedByCleanerAnnotation], cluster.Annotations[deletedByCleanerAnnotation]; got != want {
		t.Errorf("expected the mark on the server %q to stay, got %q", want, got)
	}
}

func TestPreventDeletionAppMarkIsRecoveredWhileDeleting(t *testing.T) {
	cluster := protectedCluster()
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	cluster.Labels = protected(nil)
	cluster.Annotations = map[string]string{
		helmReleaseNameAnnotation:      testName,
		helmReleaseNamespaceAnnotation: testNamespace,
	}
	app := &gsapplication.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:              testName,
			Namespace:         testNamespace,
			Annotations:       map[string]string{releaseDeletedByCleanerAnnotation: ago(time.Minute)},
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Finalizers:        []string{keepFinalizer},
		},
	}
	c := newKyvernoClient(cluster, app)

	reconcileWith(t, c, cluster, false)

	if !markedByCleaner(get(t, c, cluster).(*capi.Cluster)) {
		t.Error("expected the deleting Cluster to be marked from the App's annotation")
	}
}

func TestPreventDeletionRecoveredMarkPastDeadlineStops(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
	}{
		{name: clusterNotDeleting},
		{name: clusterDeleting, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := withInfrastructure(protectedCluster())
			if tc.deleting {
				cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			hr := releaseDeletedAt(finishDeadline+time.Hour, finishDeadline+time.Hour-time.Minute)
			aws := protectedAWSCluster()
			cm := protectedUserConfig()
			c := newKyvernoClient(cluster, hr, aws, cm)

			res := reconcileWith(t, c, cluster, false)

			if !hasPreventDeletionLabel(get(t, c, aws)) || deleted(t, c, cm) || res.requeueAfter != 0 {
				t.Error("expected the cleaner to stop at once on a recovered mark past the deadline")
			}
		})
	}
}

func TestPreventDeletionRecoveryErrorIsRetried(t *testing.T) {
	cluster := protectedCluster()
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	hr := releaseDeletedAt(time.Minute, 0)
	c := interceptor.NewClient(newKyvernoClient(cluster, hr), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	errs := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err == nil {
		t.Error("expected the error to be returned, so controller-runtime retries with backoff")
	}
	if counterValue(t, ErrorsTotal) == errs {
		t.Error("expected deletion_errors_total to grow")
	}
}

func TestPreventDeletionRetryRefreshesReleaseAnnotation(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	hr.Annotations = map[string]string{releaseDeletedByCleanerAnnotation: ago(2 * time.Hour)}
	c := interceptor.NewClient(newKyvernoClient(cluster, hr), interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	reconcileOnce(c, cluster, reconcileOptions{})

	at, err := time.Parse(time.RFC3339, get(t, c, hr).GetAnnotations()[releaseDeletedByCleanerAnnotation])
	if err != nil || time.Since(at) > time.Minute {
		t.Errorf("expected the attempt to refresh the release's annotation, got %v (%v)", at, err)
	}
}

func TestPreventDeletionFinishReadsReleaseFromServer(t *testing.T) {
	cluster := markedDeletingCluster()
	cluster.Annotations[ociRepositoryAnnotation] = testNamespace + "/" + testChart
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(nil)
	cm := protectedUserConfig()
	aws := protectedAWSCluster()
	store := newKyvernoClient(cluster, hr, oci, cm, aws)
	// the cache has not seen the live release
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if deleted(t, store, oci) || deleted(t, store, cm) || !hasPreventDeletionLabel(get(t, store, aws)) {
		t.Error("expected nothing touched while the release is live on the server")
	}
}

func TestPreventDeletionDeadlineIsCheckedBeforeLookup(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: ago(finishDeadline + time.Hour)}
	c := interceptor.NewClient(newKyvernoClient(cluster), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	errs := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err != nil || counterValue(t, ErrorsTotal) != errs {
		t.Errorf("expected a cluster past the deadline not to look up its release, got %v", res.err)
	}
}

func TestPreventDeletionLeftoverClusterNeedsFinishDone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second func(c ctrlclient.WithWatch, ctx context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object) error
	}{
		{name: "second read fails", second: func(c ctrlclient.WithWatch, ctx context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object) error {
			return apierrors.NewServiceUnavailable("try again")
		}},
		{name: "release came back", second: func(c ctrlclient.WithWatch, ctx context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object) error {
			return c.Get(ctx, key, obj)
		}},
		{name: "release came back deleting", second: func(c ctrlclient.WithWatch, ctx context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object) error {
			if err := c.Get(ctx, key, obj); err != nil {
				return err
			}
			obj.SetDeletionTimestamp(&metav1.Time{Time: time.Now()})
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := withInfrastructure(protectedCluster())
			cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
			store := newKyvernoClient(cluster, protectedHelmRelease(nil), protectedAWSCluster())
			hidden := func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
				if _, ok := obj.(*helmv2.HelmRelease); ok {
					return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			}
			cached := interceptor.NewClient(store, interceptor.Funcs{Get: hidden})
			reads := 0
			server := interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if _, ok := obj.(*helmv2.HelmRelease); ok {
						reads++
						if reads > 1 {
							return tc.second(c, ctx, key, obj)
						}
					}
					return hidden(ctx, c, key, obj, opts...)
				},
			})

			res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: server})

			if res.err != nil {
				t.Fatalf("reconcile failed: %v", res.err)
			}
			if reads < 2 {
				t.Fatalf("expected the release to be read twice, got %d", reads)
			}
			if deleted(t, store, cluster) {
				t.Error("expected the Cluster CR to stay unless every leftover was retried")
			}
		})
	}
}

func TestPreventDeletionWaitingOnGitOpsInfrastructureIsNotCountedAgain(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	aws := protectedAWSCluster()
	aws.SetLabels(protected(map[string]string{fluxLabel: testKustomization}))
	c := newKyvernoClient(cluster, hr, aws)
	ignored := counterValue(t, IgnoredTotal)

	res := reconcileWith(t, c, cluster, false)

	if got := counterValue(t, IgnoredTotal) - ignored; got != 0 {
		t.Errorf("expected the cleaner's own deletion not to count as ignored, grew by %v", got)
	}
	if res.requeueAfter != 5*time.Minute {
		t.Errorf("expected a check every 5 minutes, got %v", res.requeueAfter)
	}
}

func TestPreventDeletionRecoveryReadsKeepRulesFromServer(t *testing.T) {
	cluster := protectedCluster()
	cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	cluster.Annotations = map[string]string{ignoreClusterDeletion: testTrue}
	hr := releaseDeletedAt(time.Minute, 0)
	store := newKyvernoClient(cluster, hr)
	// the cache has not seen the ignore annotation
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				obj.SetAnnotations(nil)
			}
			return nil
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if markedByCleaner(get(t, store, cluster).(*capi.Cluster)) {
		t.Error("expected a Cluster the server shows as kept not to be marked")
	}
}

func TestPreventDeletionReleaseGoneBeforeAnnotationIsNoError(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	hr.Finalizers = nil
	c := interceptor.NewClient(newKyvernoClient(cluster, hr), interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			data, _ := patch.Data(obj)
			if _, ok := obj.(*helmv2.HelmRelease); ok && strings.Contains(string(data), releaseDeletedByCleanerAnnotation) {
				// someone deletes the release right before the annotation
				if err := c.Delete(ctx, obj); err != nil {
					return err
				}
				return apierrors.NewNotFound(schema.GroupResource{}, obj.GetName())
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	errs, succeeded := counterValue(t, ErrorsTotal), counterValue(t, SuccessTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if !deleted(t, c, hr) {
		t.Fatal("expected the release to be gone")
	}
	if res.err != nil || counterValue(t, ErrorsTotal) != errs {
		t.Errorf("expected a release gone before its annotation not to count as an error, got %v", res.err)
	}
	if counterValue(t, SuccessTotal) != succeeded || markedByCleaner(get(t, c, cluster).(*capi.Cluster)) {
		t.Error("expected a release someone else deleted not to count as the cleaner's")
	}
}

func TestPreventDeletionFailedInfrastructureReadStopsFinish(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
	}{
		{name: clusterNotDeleting},
		{name: clusterDeleting, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := withInfrastructure(protectedCluster())
			cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
			if tc.deleting {
				cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			aws := protectedAWSCluster()
			aws.SetLabels(protected(map[string]string{fluxLabel: testKustomization}))
			cm := protectedUserConfig()
			store := newKyvernoClient(cluster, aws, cm)
			c := withoutUnstructuredReads(store, apierrors.NewServiceUnavailable("try again"))
			errs := counterValue(t, ErrorsTotal)

			res := reconcileOnce(c, cluster, reconcileOptions{})

			if res.err != nil {
				t.Fatalf("expected the failure to be retried by requeue, got %v", res.err)
			}
			if got := counterValue(t, ErrorsTotal) - errs; got != 1 {
				t.Errorf("expected deletion_errors_total to grow by 1, grew by %v", got)
			}
			if !tc.deleting && res.requeueAfter != 5*time.Minute {
				t.Errorf("expected a retry every 5 minutes, got %v", res.requeueAfter)
			}

			if (!tc.deleting && deleted(t, store, cluster)) || !hasPreventDeletion(t, store, cluster) {
				t.Error("expected the Cluster CR to stay, with its label, while its infrastructure cannot be read")
			}
			if deleted(t, store, cm) {
				t.Error("expected nothing else touched while the infrastructure cannot be read")
			}
			if tc.deleting && res.requeueAfter != time.Minute {
				t.Errorf("expected a retry every minute, got %v", res.requeueAfter)
			}
		})
	}
}

func TestPreventDeletionRecoveryWhileNotDeletingReadsKeepRulesFromServer(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{ignoreClusterDeletion: testTrue}
	hr := releaseDeletedAt(time.Minute, 0)
	store := newKyvernoClient(cluster, hr)
	// the cache has not seen the ignore annotation
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				obj.SetAnnotations(nil)
			}
			return nil
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if markedByCleaner(get(t, store, cluster).(*capi.Cluster)) {
		t.Error("expected a Cluster the server shows as kept not to be marked")
	}
}

func TestPreventDeletionFailedReleaseReadRetriesSoon(t *testing.T) {
	cluster := markedDeletingCluster()
	aws := protectedAWSCluster()
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, protectedHelmRelease(nil), aws, cm)
	c := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	errs := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err != nil {
		t.Fatalf("expected the failure to be retried by requeue, got %v", res.err)
	}
	if res.requeueAfter != time.Minute {
		t.Errorf("expected a retry every minute after a failed read, got %v", res.requeueAfter)
	}
	if got := counterValue(t, ErrorsTotal) - errs; got != 1 {
		t.Errorf("expected deletion_errors_total to grow by 1, grew by %v", got)
	}
	if !hasPreventDeletionLabel(get(t, store, aws)) || deleted(t, store, cm) {
		t.Error("expected nothing touched after a failed read")
	}
}

func TestPreventDeletionClusterGoneOnServerIsNotCounted(t *testing.T) {
	cluster := protectedCluster()
	hr := releaseDeletedAt(time.Minute, 0)
	store := newKyvernoClient(hr)
	// the cache still has the Cluster the API server already removed
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if got, ok := obj.(*capi.Cluster); ok {
				cluster.DeepCopyInto(got)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	ignored, errs := counterValue(t, IgnoredTotal), counterValue(t, ErrorsTotal)

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if counterValue(t, IgnoredTotal) != ignored || counterValue(t, ErrorsTotal) != errs {
		t.Error("expected a Cluster gone on the server to count nothing")
	}
}

func TestPreventDeletionServerMarkWithKeepRuleStops(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt(), ignoreClusterDeletion: testTrue}
	hr := releaseDeletedAt(time.Minute, 0)
	aws := protectedAWSCluster()
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, hr, aws, cm)
	// the cache has seen neither the mark nor the ignore annotation
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				obj.SetAnnotations(nil)
			}
			return nil
		},
	})

	errs := counterValue(t, ErrorsTotal)

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if !hasPreventDeletionLabel(get(t, store, aws)) || deleted(t, store, cm) || !hasPreventDeletion(t, store, cluster) {
		t.Error("expected a Cluster the server shows as kept to be left alone")
	}
	if counterValue(t, ErrorsTotal) != errs {
		t.Error("expected stopping a kept cluster to count no error")
	}
}

func TestPreventDeletionPartialLabelRemovalIsFinishedNextPass(t *testing.T) {
	cluster := withInfrastructure(protectedCluster())
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	aws := protectedAWSCluster()
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, aws, cm)
	failed := false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			if _, ok := obj.(*unstructured.Unstructured); ok && !failed {
				failed = true
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	reconcileOnce(c, cluster, reconcileOptions{})
	if !failed {
		t.Fatal("expected the AWSCluster patch to fail on the first pass")
	}
	if deleted(t, store, cluster) || deleted(t, store, cm) || !hasPreventDeletionLabel(get(t, store, aws)) {
		t.Fatal("expected the first pass to stop at the failed label removal")
	}
	if hasPreventDeletion(t, store, cluster) {
		t.Fatal("expected the first pass to remove the Cluster's label before the AWSCluster's failed")
	}

	reconcileOnce(c, get(t, store, cluster).(*capi.Cluster), reconcileOptions{})

	if !deleted(t, store, cluster) || !deleted(t, store, cm) || hasPreventDeletionLabel(get(t, store, aws)) {
		t.Error("expected the next pass to finish the deletion")
	}
}

// cachedWithout is a client whose cache has not seen one annotation of the Cluster.
func cachedWithout(store ctrlclient.WithWatch, annotation string) ctrlclient.WithWatch {
	return interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				annotations := obj.GetAnnotations()
				delete(annotations, annotation)
				obj.SetAnnotations(annotations)
			}
			return nil
		},
	})
}

func TestPreventDeletionKeepRuleOnServerKeepsLeftoverCluster(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleting bool
	}{
		{name: clusterNotDeleting},
		{name: clusterDeleting, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := withInfrastructure(protectedCluster())
			cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt(), ignoreClusterDeletion: testTrue}
			if tc.deleting {
				cluster.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			}
			aws := protectedAWSCluster()
			cm := protectedUserConfig()
			store := newKyvernoClient(cluster, aws, cm)

			// the cache has the mark, but not the ignore annotation
			res := reconcileOnce(cachedWithout(store, ignoreClusterDeletion), cluster, reconcileOptions{apiReader: store})

			if res.err != nil {
				t.Fatalf("reconcile failed: %v", res.err)
			}
			if (!tc.deleting && deleted(t, store, cluster)) || !hasPreventDeletion(t, store, cluster) || !hasPreventDeletionLabel(get(t, store, aws)) || deleted(t, store, cm) {
				t.Error("expected a Cluster the server shows as kept to be left alone")
			}
		})
	}
}

func TestPreventDeletionReleaseGoneOnServerUsesServerMark(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	cm := protectedUserConfig()
	store := newKyvernoClient(cluster, cm)
	// the cache still has the release and has not seen the mark
	cachedHR := protectedHelmRelease(nil)
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if hr, ok := obj.(*helmv2.HelmRelease); ok {
				cachedHR.DeepCopyInto(hr)
				return nil
			}
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*capi.Cluster); ok {
				obj.SetAnnotations(nil)
			}
			return nil
		},
	})
	ignored := counterValue(t, IgnoredTotal)

	res := reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if counterValue(t, IgnoredTotal) != ignored {
		t.Error("expected the cleaner's own deletion not to count as ignored")
	}
	if !deleted(t, store, cm) || !deleted(t, store, cluster) {
		t.Error("expected the leftovers of the cleaner's own deletion to be retried")
	}
}

func TestPreventDeletionMarkedClusterKeptIsNotCountedAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(hr *helmv2.HelmRelease)
		opts  reconcileOptions
	}{
		// with the switch off, the label put back on the Cluster keeps it
		{name: "label put back", setup: func(hr *helmv2.HelmRelease) {}, opts: reconcileOptions{switchOff: true}},
		{name: "release became GitOps-managed", setup: func(hr *helmv2.HelmRelease) {
			hr.Labels = protected(map[string]string{fluxLabel: testKustomization})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := protectedCluster()
			cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
			hr := protectedHelmRelease(nil)
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			tc.setup(hr)
			c := newKyvernoClient(cluster, hr)
			ignored := counterValue(t, IgnoredTotal)

			res := reconcileOnce(c, cluster, tc.opts)

			if res.err != nil {
				t.Fatalf("reconcile failed: %v", res.err)
			}
			if counterValue(t, IgnoredTotal) != ignored {
				t.Error("expected a cluster the cleaner already counted not to count as ignored again")
			}
		})
	}
}

func TestPreventDeletionServerOnlyMarkPastDeadlineStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark string
	}{
		{name: "older than 7 days", mark: ago(finishDeadline + time.Hour)},
		{name: "not a time", mark: "yesterday"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := withInfrastructure(protectedCluster())
			cluster.Annotations = map[string]string{deletedByCleanerAnnotation: tc.mark}
			hr := protectedHelmRelease(nil)
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			aws := protectedAWSCluster()
			cm := protectedUserConfig()
			store := newKyvernoClient(cluster, hr, aws, cm)

			ignored := counterValue(t, IgnoredTotal)

			res := reconcileOnce(cachedWithout(store, deletedByCleanerAnnotation), cluster, reconcileOptions{apiReader: store})

			if res.err != nil {
				t.Fatalf("reconcile failed: %v", res.err)
			}
			if !hasPreventDeletionLabel(get(t, store, aws)) || deleted(t, store, cm) || res.requeueAfter != 0 {
				t.Error("expected the cleaner to stop on a mark it may no longer finish")
			}
			// without the server's mark it would count the release as someone else's
			if counterValue(t, IgnoredTotal) != ignored {
				t.Error("expected stopping a marked cluster to count nothing")
			}
		})
	}
}

// failingClusterReads is a reader whose Cluster reads fail.
func failingClusterReads(c ctrlclient.WithWatch) ctrlclient.WithWatch {
	return interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*capi.Cluster); ok {
				return apierrors.NewServiceUnavailable("try again")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func TestPreventDeletionDryRunDoesNotReadTheClusterFromTheServer(t *testing.T) {
	cluster := protectedCluster()
	c := newKyvernoClient(cluster, protectedHelmRelease(nil))

	res := reconcileOnce(c, cluster, reconcileOptions{dryRun: true, apiReader: failingClusterReads(c)})

	if res.err != nil {
		t.Errorf("expected dry run not to read the Cluster from the API server, got %v", res.err)
	}
}

func TestPreventDeletionFailedServerReadIsReturned(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)
	errs := counterValue(t, ErrorsTotal)

	res := reconcileOnce(c, cluster, reconcileOptions{apiReader: failingClusterReads(c)})

	if res.err == nil {
		t.Error("expected the error to be returned, so controller-runtime retries with backoff")
	}
	if deleted(t, c, hr) || !hasPreventDeletion(t, c, cluster) {
		t.Error("expected nothing touched without the API server's copy of the Cluster")
	}
	// controller-runtime counts failed reconciles itself
	if counterValue(t, ErrorsTotal) != errs {
		t.Error("expected a failed Cluster read not to count as a deletion error")
	}
}

func TestPreventDeletionKeptOCIRepositoryListsNothing(t *testing.T) {
	cluster := markedDeletingCluster()
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	cluster.Annotations[ociRepositoryAnnotation] = testNamespace + "/" + testChart
	oci := protectedOCIRepository(nil)
	store := newKyvernoClient(cluster, oci)
	lists := 0
	c := interceptor.NewClient(store, interceptor.Funcs{
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			if _, ok := list.(*helmv2.HelmReleaseList); ok {
				lists++
			}
			return c.List(ctx, list, opts...)
		},
	})

	// with the switch off, the labelled OCIRepository is kept
	res := reconcileOnce(c, cluster, reconcileOptions{switchOff: true})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}

	if deleted(t, store, oci) {
		t.Fatal("expected the labelled OCIRepository to be kept")
	}
	if lists != 0 {
		t.Errorf("expected no HelmRelease list for an OCIRepository that is kept anyway, got %d", lists)
	}
}

func TestPreventDeletionOCIRepositoryChecksReadTheServer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(oci *sourcev1.OCIRepository) []ctrlclient.Object
	}{
		{name: "GitOps-managed", setup: func(oci *sourcev1.OCIRepository) []ctrlclient.Object {
			oci.Labels = protected(map[string]string{fluxLabel: testKustomization})
			return nil
		}},
		{name: "referenced by another HelmRelease", setup: func(oci *sourcev1.OCIRepository) []ctrlclient.Object {
			other := protectedHelmRelease(nil)
			other.Name = testOther
			return []ctrlclient.Object{other}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := markedDeletingCluster()
			hr := protectedHelmRelease(nil)
			hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			oci := protectedOCIRepository(nil)
			objs := append([]ctrlclient.Object{cluster, hr, oci, protectedAWSCluster()}, tc.setup(oci)...)
			store := newKyvernoClient(objs...)
			// the cache has seen neither the Flux label nor the other HelmRelease
			cached := interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*sourcev1.OCIRepository); ok {
						obj.SetLabels(protected(nil))
					}
					return nil
				},
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					if err := c.List(ctx, list, opts...); err != nil {
						return err
					}
					if hrs, ok := list.(*helmv2.HelmReleaseList); ok {
						kept := hrs.Items[:0]
						for _, item := range hrs.Items {
							if item.Name != testOther {
								kept = append(kept, item)
							}
						}
						hrs.Items = kept
					}
					return nil
				},
			})

			reconcileOnce(cached, cluster, reconcileOptions{apiReader: store})

			if deleted(t, store, oci) || !hasPreventDeletion(t, store, oci) {
				t.Error("expected the OCIRepository the API server shows as kept to be left alone")
			}
		})
	}
}

func TestPreventDeletionReferenceOnLaterPageKeepsOCIRepository(t *testing.T) {
	cluster := markedDeletingCluster()
	hr := protectedHelmRelease(nil)
	hr.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	oci := protectedOCIRepository(nil)
	other := protectedHelmRelease(nil)
	other.Name = testOther
	store := newKyvernoClient(cluster, hr, oci, other, protectedAWSCluster())
	// the API server pages the list: the other reference is on the second page
	pages := 0
	server := interceptor.NewClient(store, interceptor.Funcs{
		List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
			hrs, ok := list.(*helmv2.HelmReleaseList)
			if !ok {
				return c.List(ctx, list, opts...)
			}
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			o := (&ctrlclient.ListOptions{}).ApplyOptions(opts)
			pages++
			if o.Limit == 0 {
				return errors.New("expected a paged list")
			}
			if pages > 2 {
				return errors.New("expected the continue token to be passed")
			}
			var page []helmv2.HelmRelease
			for _, item := range hrs.Items {
				if (item.Name == testOther) == (o.Continue == "page-2") {
					page = append(page, item)
				}
			}
			hrs.Items = page
			if o.Continue == "" {
				hrs.Continue = "page-2"
			}
			return nil
		},
	})

	res := reconcileOnce(store, cluster, reconcileOptions{apiReader: server})

	if res.err != nil {
		t.Fatalf("reconcile failed: %v", res.err)
	}
	if pages != 2 {
		t.Fatalf("expected two pages to be read, got %d", pages)
	}
	if deleted(t, store, oci) || !hasPreventDeletion(t, store, oci) {
		t.Error("expected an OCIRepository referenced on a later page to be kept")
	}
}

func TestPreventDeletionDryRunReadsTheOCIRepositoryFromTheServer(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	oci := protectedOCIRepository(map[string]string{fluxLabel: testKustomization})
	store := newKyvernoClient(cluster, hr, oci)
	// the cache has not seen the Flux label
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if _, ok := obj.(*sourcev1.OCIRepository); ok {
				obj.SetLabels(protected(nil))
			}
			return nil
		},
	})

	res := reconcileOnce(cached, cluster, reconcileOptions{dryRun: true, apiReader: store})

	if n := countContaining(res.logs, "DryRun: would remove label", sourcev1.OCIRepositoryKind); n != 0 {
		t.Errorf("expected dry run not to report a GitOps-managed OCIRepository, got %d lines", n)
	}
	if countContaining(res.logs, "in OCIRepository. It will be kept") != 1 {
		t.Error("expected dry run to keep the OCIRepository for its Flux label on the API server")
	}
}
