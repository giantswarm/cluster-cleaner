package controllers

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	gsapplication "github.com/giantswarm/apiextensions-application/api/v1alpha1"
	"github.com/giantswarm/k8smetadata/pkg/label"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var (
	fakeScheme = runtime.NewScheme()
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(fakeScheme))
	_ = capi.AddToScheme(fakeScheme)
	_ = gsapplication.AddToScheme(fakeScheme)
	_ = helmv2.AddToScheme(fakeScheme)
	_ = sourcev1.AddToScheme(fakeScheme)
}

func TestClusterController(t *testing.T) {
	testCases := []struct {
		name                   string
		dryRun                 bool
		expectedDeletion       bool
		expectedEventTriggered bool

		cluster *capi.Cluster
	}{
		// cluster marked for deletion
		{
			name:                   "case 0 - vintage",
			expectedDeletion:       true,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Labels: map[string]string{
						"cluster-operator.giantswarm.io/version": "5.1.1",
					},
					Annotations: map[string]string{},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// cluster not yet marked for deletion
		{
			name:                   "case 1",
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-5 * time.Hour),
					},
					Annotations: map[string]string{},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// only send event for a cluster being marked for deletion
		{
			name:                   "case 2",
			expectedDeletion:       false,
			expectedEventTriggered: true,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-eventDefaultTTL),
					},
					Annotations: map[string]string{},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// cluster will be ignored
		{
			name:                   "case 3",
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-eventDefaultTTL),
					},
					Annotations: map[string]string{
						ignoreClusterDeletion: "true",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// only dry-run mode
		{
			name:                   "case 4",
			dryRun:                 true,
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// keep-until label has not expired and but the defaultTTL for cluster deletion has expired
		// cluster should be kept
		{
			name:                   "case 5",
			dryRun:                 false,
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-24 * time.Hour),
					},
					Annotations: map[string]string{},
					Labels: map[string]string{
						keepUntil: "2099-12-01",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// keep-until label is set to today - cluster should be kept through the entire day
		{
			name:                   "case 5b - keep-until today",
			dryRun:                 false,
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-12 * time.Hour),
					},
					Annotations: map[string]string{},
					Labels: map[string]string{
						keepUntil: time.Now().UTC().Format(keepUntilTimeLayout),
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// keep-until label has expired and cluster will be deleted
		{
			name:                   "case 6 - vintage",
			dryRun:                 false,
			expectedDeletion:       true,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-12 * time.Hour),
					},
					Annotations: map[string]string{},
					Labels: map[string]string{
						keepUntil:                                "2020-12-08",
						"cluster-operator.giantswarm.io/version": "5.1.1",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// cluster managed by Flux shouldn't ever be deleted
		{
			name:                   "case 7 - vintage",
			dryRun:                 false,
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						"kustomize.toolkit.fluxcd.io/name": "flux",
					},
					Labels: map[string]string{
						"cluster-operator.giantswarm.io/version": "5.1.1",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
		// cluster managed by Flux shouldn't ever be deleted
		{
			name:                   "case 8 - capi",
			dryRun:                 false,
			expectedDeletion:       false,
			expectedEventTriggered: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						"kustomize.toolkit.fluxcd.io/name": "flux",
					},
					Labels: map[string]string{},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
		},
	}
	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(tc.cluster).Build()
			fakeRecorder := record.NewFakeRecorder(1)
			r := &ClusterReconciler{
				Client:   fakeClient,
				Scheme:   fakeScheme,
				Log:      ctrl.Log.WithName("fake"),
				recorder: fakeRecorder,
				DryRun:   tc.dryRun,
			}
			ctx := context.TODO()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}})
			if err != nil {
				t.Error(err)
			}

			obj := &capi.Cluster{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}, obj)
			if err != nil {
				t.Error(err)
			}

			if tc.expectedDeletion && obj.DeletionTimestamp == nil {
				t.Errorf("expected deletion timestamp to be set")
			}

			triggered := false
			for eventsLeft := true; eventsLeft; {
				select {
				case event := <-fakeRecorder.Events:
					if strings.Contains(event, "ClusterMarkedForDeletion") {
						t.Log(event)
						triggered = true
					} else {
						t.Fatalf("test case %v failed. unexpected event %v", tc.name, event)
					}
				default:
					eventsLeft = false
				}
			}
			assert.Equal(t, tc.expectedEventTriggered, triggered, "test case %v failed.", tc.name)
		})
	}
}

func TestClusterAppDeletion(t *testing.T) {
	testCases := []struct {
		name                    string
		dryRun                  bool
		expectedClusterDeletion bool

		cluster *capi.Cluster
		apps    []struct {
			app              *gsapplication.App
			expectedDeletion bool
		}
	}{
		// app marked for deletion
		{
			name:                    "case 0 - app delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			apps: []struct {
				app              *gsapplication.App
				expectedDeletion bool
			}{
				{
					expectedDeletion: true,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
		// nothing marked for deletion
		{
			name:                    "case 1 - no delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			apps: []struct {
				app              *gsapplication.App
				expectedDeletion bool
			}{
				{
					expectedDeletion: false,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
		// cluster marked for deletion
		{
			name:                    "case 2 - vintage cluster delete",
			expectedClusterDeletion: true,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Labels: map[string]string{
						"cluster-operator.giantswarm.io/version": "5.1.1",
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			apps: []struct {
				app              *gsapplication.App
				expectedDeletion bool
			}{},
		},
		// multiple apps marked for deletion
		{
			name:                    "case 3 - multiple app delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			apps: []struct {
				app              *gsapplication.App
				expectedDeletion bool
			}{
				{
					expectedDeletion: true,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
				{
					expectedDeletion: false,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test2",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster:                      "test",
								"kustomize.toolkit.fluxcd.io/name": "flux",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
				{
					expectedDeletion: true,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-default-apps",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
				{
					expectedDeletion: false,
					app: &gsapplication.App{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "coredns",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster:                  "test",
								"app.kubernetes.io/managed-by": "Helm",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
	}
	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			fakeClientBuilder := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(tc.cluster)
			for _, app := range tc.apps {
				fakeClientBuilder = fakeClientBuilder.WithObjects(app.app)
			}
			fakeClient := fakeClientBuilder.Build()
			fakeRecorder := record.NewFakeRecorder(1)
			r := &ClusterReconciler{
				Client:   fakeClient,
				Scheme:   fakeScheme,
				Log:      ctrl.Log.WithName("fake"),
				recorder: fakeRecorder,
				DryRun:   tc.dryRun,
			}
			ctx := context.TODO()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}})
			if err != nil {
				t.Error(err)
			}

			cluster := &capi.Cluster{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}, cluster)
			if err != nil {
				t.Error(err)
			}

			if tc.expectedClusterDeletion && cluster.DeletionTimestamp == nil {
				t.Errorf("expected deletion timestamp to be set on cluster")
			}

			if !tc.expectedClusterDeletion {
				for _, a := range tc.apps {
					app := &gsapplication.App{}
					err = fakeClient.Get(ctx, types.NamespacedName{Name: a.app.GetName(), Namespace: a.app.GetNamespace()}, app)
					if err != nil {
						t.Error(err)
					}

					if a.expectedDeletion && app.DeletionTimestamp == nil {
						t.Errorf("expected deletion timestamp to be set on app")
					} else if !a.expectedDeletion && app.DeletionTimestamp != nil {
						t.Errorf("not expecting deletion timestamp to be set on app")
					}
				}
			}
			if t.Failed() {
				t.Logf("Test case '%s' failed", tc.name)
			}
		})
	}
}

func TestClusterHelmReleaseDeletion(t *testing.T) {
	const hrTargetNamespace = "org-test"

	testCases := []struct {
		name                    string
		expectedClusterDeletion bool

		cluster      *capi.Cluster
		helmReleases []struct {
			hr               *helmv2.HelmRelease
			expectedDeletion bool
		}
	}{
		// HelmRelease marked for deletion - no App CR exists for this cluster,
		// so the App-CR lookup falls back to HelmRelease
		{
			name:                    "case 0 - helmrelease delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			helmReleases: []struct {
				hr               *helmv2.HelmRelease
				expectedDeletion bool
			}{
				{
					expectedDeletion: true,
					hr: &helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
				{
					expectedDeletion: true,
					hr: &helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-default-apps",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
		// HelmRelease with spec.targetNamespace: Helm annotations point at the
		// "<targetNamespace>-<name>" release, so the HelmRelease is found via the Flux labels
		{
			name:                    "case 0b - helmrelease with targetNamespace delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: hrTargetNamespace,
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Labels: map[string]string{
						fluxHelmReleaseNameLabel:      "test",
						fluxHelmReleaseNamespaceLabel: "flux-system",
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      hrTargetNamespace + "-test",
						helmReleaseNamespaceAnnotation: hrTargetNamespace,
					},
				},
			},
			helmReleases: []struct {
				hr               *helmv2.HelmRelease
				expectedDeletion bool
			}{
				{
					expectedDeletion: true,
					hr: &helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{
							Name:       "test",
							Namespace:  "flux-system",
							Finalizers: []string{"test.giantswarm.io/keep"},
						},
						Spec: helmv2.HelmReleaseSpec{TargetNamespace: hrTargetNamespace},
					},
				},
			},
		},
		// nothing marked for deletion - TTL not reached
		{
			name:                    "case 1 - no delete",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			helmReleases: []struct {
				hr               *helmv2.HelmRelease
				expectedDeletion bool
			}{
				{
					expectedDeletion: false,
					hr: &helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster: "test",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
		// HelmRelease carrying the Flux Kustomize label is the MC's own release - ignored
		{
			name:                    "case 2 - flux-managed helmrelease ignored",
			expectedClusterDeletion: false,

			cluster: &capi.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "default",
					CreationTimestamp: metav1.Time{
						Time: time.Now().Add(-defaultTTL),
					},
					Annotations: map[string]string{
						helmReleaseNameAnnotation:      "test",
						helmReleaseNamespaceAnnotation: "default",
					},
					Finalizers: []string{
						"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
					},
				},
			},
			helmReleases: []struct {
				hr               *helmv2.HelmRelease
				expectedDeletion bool
			}{
				{
					expectedDeletion: false,
					hr: &helmv2.HelmRelease{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: "default",
							Labels: map[string]string{
								label.Cluster:                      "test",
								"kustomize.toolkit.fluxcd.io/name": "flux",
							},
							Finalizers: []string{
								"test.giantswarm.io/keep",
							},
						},
					},
				},
			},
		},
	}
	for i, tc := range testCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			fakeClientBuilder := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(tc.cluster)
			for _, hr := range tc.helmReleases {
				fakeClientBuilder = fakeClientBuilder.WithObjects(hr.hr)
			}
			fakeClient := fakeClientBuilder.Build()
			fakeRecorder := record.NewFakeRecorder(1)
			r := &ClusterReconciler{
				Client:   fakeClient,
				Scheme:   fakeScheme,
				Log:      ctrl.Log.WithName("fake"),
				recorder: fakeRecorder,
			}
			ctx := context.TODO()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}})
			if err != nil {
				t.Error(err)
			}

			cluster := &capi.Cluster{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: tc.cluster.GetName(), Namespace: tc.cluster.GetNamespace()}, cluster)
			if err != nil {
				t.Error(err)
			}

			if tc.expectedClusterDeletion && cluster.DeletionTimestamp == nil {
				t.Errorf("expected deletion timestamp to be set on cluster")
			}

			if !tc.expectedClusterDeletion {
				for _, hr := range tc.helmReleases {
					got := &helmv2.HelmRelease{}
					err = fakeClient.Get(ctx, types.NamespacedName{Name: hr.hr.GetName(), Namespace: hr.hr.GetNamespace()}, got)
					if err != nil {
						t.Error(err)
					}

					if hr.expectedDeletion && got.DeletionTimestamp == nil {
						t.Errorf("expected deletion timestamp to be set on HelmRelease")
					} else if !hr.expectedDeletion && got.DeletionTimestamp != nil {
						t.Errorf("not expecting deletion timestamp to be set on HelmRelease")
					}
				}
			}
			if t.Failed() {
				t.Logf("Test case '%s' failed", tc.name)
			}
		})
	}
}

// TestClusterOCIRepositoryDeletion covers cleanup of the OCIRepository a HelmRelease
// points to via spec.chartRef, alongside the HelmRelease itself.
func TestClusterOCIRepositoryDeletion(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "test-chart",
			},
		},
	}
	oci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-chart",
			Namespace: "default",
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, hr, oci).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotOci := &sourcev1.OCIRepository{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test-chart", Namespace: "default"}, gotOci); err != nil {
		t.Error(err)
	}
	if gotOci.DeletionTimestamp == nil {
		t.Errorf("expected OCIRepository to be deleted alongside its HelmRelease")
	}
}

// TestClusterOCIRepositorySharedByOtherHelmReleaseIsKept covers the safety check: an
// OCIRepository still referenced by another cluster's HelmRelease must not be deleted.
func TestClusterOCIRepositorySharedByOtherHelmReleaseIsKept(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "test-chart",
			},
		},
	}
	otherHr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-cluster",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "other-cluster",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "test-chart",
			},
		},
	}
	oci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-chart",
			Namespace: "default",
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, hr, otherHr, oci).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotOci := &sourcev1.OCIRepository{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test-chart", Namespace: "default"}, gotOci); err != nil {
		t.Error(err)
	}
	if gotOci.DeletionTimestamp != nil {
		t.Errorf("expected OCIRepository to be kept while another HelmRelease still references it")
	}
}

// TestClusterOCIRepositoryFluxManagedIsKept covers the GitOps-skip check: an
// OCIRepository managed by a Flux Kustomization must not be deleted.
func TestClusterOCIRepositoryFluxManagedIsKept(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "test-chart",
			},
		},
	}
	oci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-chart",
			Namespace: "default",
			Labels: map[string]string{
				"kustomize.toolkit.fluxcd.io/name": "flux",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, hr, oci).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotOci := &sourcev1.OCIRepository{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test-chart", Namespace: "default"}, gotOci); err != nil {
		t.Error(err)
	}
	if gotOci.DeletionTimestamp != nil {
		t.Errorf("expected Flux-managed OCIRepository to be kept")
	}
}

// TestClusterOCIRepositoryDeletionForDefaultApps covers OCIRepository cleanup for the
// <cluster>-default-apps HelmRelease, independently from the primary release's own.
func TestClusterOCIRepositoryDeletionForDefaultApps(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "test-chart",
			},
		},
	}
	defaultAppsHr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-default-apps",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "OCIRepository",
				Name: "default-apps-chart",
			},
		},
	}
	oci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-chart",
			Namespace: "default",
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}
	defaultAppsOci := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-apps-chart",
			Namespace: "default",
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, hr, defaultAppsHr, oci, defaultAppsOci).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotOci := &sourcev1.OCIRepository{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test-chart", Namespace: "default"}, gotOci); err != nil {
		t.Error(err)
	}
	if gotOci.DeletionTimestamp == nil {
		t.Errorf("expected primary release's OCIRepository to be deleted")
	}

	gotDefaultAppsOci := &sourcev1.OCIRepository{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "default-apps-chart", Namespace: "default"}, gotDefaultAppsOci); err != nil {
		t.Error(err)
	}
	if gotDefaultAppsOci.DeletionTimestamp == nil {
		t.Errorf("expected default-apps release's OCIRepository to be deleted")
	}
}

// TestClusterHelmReleaseNonOCIChartRefIgnored covers HelmReleases whose chartRef
// points at something other than an OCIRepository (e.g. a pre-built HelmChart) -
// cluster teardown must still succeed with no attempt to touch an OCIRepository.
func TestClusterHelmReleaseNonOCIChartRefIgnored(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind: "HelmChart",
				Name: "test-chart",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, hr).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotHr := &helmv2.HelmRelease{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, gotHr); err != nil {
		t.Error(err)
	}
	if gotHr.DeletionTimestamp == nil {
		t.Errorf("expected HelmRelease to be deleted regardless of chartRef kind")
	}
}

// TestClusterAppTakesPrecedenceOverHelmRelease covers the migration window where a
// cluster's release could be represented by either mechanism: the App CR path is
// tried first, and only falls back to HelmRelease when no App CR is found.
func TestClusterAppTakesPrecedenceOverHelmRelease(t *testing.T) {
	cluster := &capi.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-defaultTTL),
			},
			Annotations: map[string]string{
				helmReleaseNameAnnotation:      "test",
				helmReleaseNamespaceAnnotation: "default",
			},
			Finalizers: []string{
				"operatorkit.giantswarm.io/cluster-operator-cluster-controller",
			},
		},
	}
	app := &gsapplication.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			Labels: map[string]string{
				label.Cluster: "test",
			},
			Finalizers: []string{
				"test.giantswarm.io/keep",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(fakeScheme).WithObjects(cluster, app, hr).Build()
	r := &ClusterReconciler{
		Client:   fakeClient,
		Scheme:   fakeScheme,
		Log:      ctrl.Log.WithName("fake"),
		recorder: record.NewFakeRecorder(1),
	}
	ctx := context.TODO()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: cluster.GetName(), Namespace: cluster.GetNamespace()}})
	if err != nil {
		t.Error(err)
	}

	gotApp := &gsapplication.App{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, gotApp); err != nil {
		t.Error(err)
	}
	if gotApp.DeletionTimestamp == nil {
		t.Errorf("expected App CR to be deleted")
	}

	gotHr := &helmv2.HelmRelease{}
	if err := fakeClient.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, gotHr); err != nil {
		t.Error(err)
	}
	if gotHr.DeletionTimestamp != nil {
		t.Errorf("expected HelmRelease to be left untouched while an App CR exists")
	}
}
