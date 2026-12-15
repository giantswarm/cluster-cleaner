package controllers

import (
	"context"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func isCluster(obj ctrlclient.Object) bool {
	_, ok := obj.(*capi.Cluster)
	return ok
}

func isHelmRelease(obj ctrlclient.Object) bool {
	_, ok := obj.(*helmv2.HelmRelease)
	return ok
}

// afterFirstPatch runs then once, right after the first patch of an object that match
// accepts: the window between the cleaner's last read of the keep rules and its delete.
func afterFirstPatch(match func(ctrlclient.Object) bool, then func()) interceptor.Funcs {
	done := false
	return interceptor.Funcs{
		Patch: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, p ctrlclient.Patch, opts ...ctrlclient.PatchOption) error {
			if err := c.Patch(ctx, obj, p, opts...); err != nil {
				return err
			}
			if !done && match(obj) {
				done = true
				then()
			}
			return nil
		},
	}
}

// update changes the API server's copy of obj.
func update(t *testing.T, c ctrlclient.Client, obj ctrlclient.Object, change func(ctrlclient.Object)) {
	t.Helper()
	got := get(t, c, obj)
	change(got)
	if err := c.Update(context.TODO(), got); err != nil {
		t.Fatalf("unable to change %s: %v", obj.GetName(), err)
	}
}

func addKeepUntil(obj ctrlclient.Object) {
	l := obj.GetLabels()
	l[keepUntil] = time.Now().AddDate(0, 0, 1).Format(keepUntilTimeLayout)
	obj.SetLabels(l)
}

func addIgnore(obj ctrlclient.Object) {
	obj.SetAnnotations(map[string]string{ignoreClusterDeletion: testTrue})
}

func suspend(obj ctrlclient.Object) {
	if hr, ok := obj.(*helmv2.HelmRelease); ok {
		hr.Spec.Suspend = true
	}
}

func TestDeleteRaceVintageClusterKeepUntilAddedAfterLabelRemoval(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = protected(map[string]string{clusterOperatorVersion: testVintageVersion})
	store := newKyvernoClient(cluster)
	c := interceptor.NewClient(store, afterFirstPatch(isCluster, func() { update(t, store, cluster, addKeepUntil) }))
	ignored := counterValue(t, IgnoredTotal)

	reconcileOnce(c, cluster, reconcileOptions{})

	if deleted(t, store, cluster) {
		t.Error("expected the Cluster to be kept: a keep-until label was added after the label removal")
	}
	if counterValue(t, IgnoredTotal) != ignored+1 {
		t.Error("expected the kept Cluster to be counted as ignored once")
	}
}

func TestDeleteRaceHelmReleaseClusterIgnoredAfterLabelRemoval(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	// the cleaner patches the release last before it deletes it
	c := interceptor.NewClient(store, afterFirstPatch(isHelmRelease, func() { update(t, store, cluster, addIgnore) }))

	reconcileOnce(c, cluster, reconcileOptions{})

	if deleted(t, store, hr) {
		t.Error("expected the HelmRelease to be kept: the Cluster got the ignore annotation before the delete")
	}
	if markedByCleaner(get(t, store, cluster).(*capi.Cluster)) {
		t.Error("expected the Cluster not to be marked when nothing was deleted")
	}
}

func TestDeleteRaceHelmReleaseSuspendedAfterLabelRemoval(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	c := interceptor.NewClient(store, afterFirstPatch(isHelmRelease, func() { update(t, store, hr, suspend) }))

	reconcileOnce(c, cluster, reconcileOptions{})

	if deleted(t, store, hr) {
		t.Error("expected the HelmRelease to be kept: it was suspended before the delete")
	}
}

func TestDeleteRaceLeftoverClusterKeepUntilAddedAfterLabelRemoval(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	store := newKyvernoClient(cluster)
	c := interceptor.NewClient(store, afterFirstPatch(isCluster, func() { update(t, store, cluster, addKeepUntil) }))

	reconcileOnce(c, cluster, reconcileOptions{})

	if deleted(t, store, cluster) {
		t.Error("expected the leftover Cluster to be kept: a keep-until label was added after the label removal")
	}
}

// A change after the cleaner's last read is stopped by the API server and checked again
// later, without an error.
func TestDeleteRaceChangeDuringDeleteStopsTheDelete(t *testing.T) {
	vintage := protectedCluster()
	vintage.Labels = protected(map[string]string{clusterOperatorVersion: testVintageVersion})
	leftover := protectedCluster()
	leftover.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	withRelease := protectedCluster()
	hr := protectedHelmRelease(nil)

	for name, tc := range map[string]struct {
		cluster *capi.Cluster
		objs    []ctrlclient.Object
		target  ctrlclient.Object
		match   func(ctrlclient.Object) bool
	}{
		"vintage cluster":  {vintage, []ctrlclient.Object{vintage}, vintage, isCluster},
		"leftover cluster": {leftover, []ctrlclient.Object{leftover}, leftover, isCluster},
		"helm release":     {withRelease, []ctrlclient.Object{withRelease, hr}, hr, isHelmRelease},
	} {
		t.Run(name, func(t *testing.T) {
			store := newKyvernoClient(tc.objs...)
			changed := false
			c := interceptor.NewClient(store, interceptor.Funcs{
				Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					if tc.match(obj) && !changed {
						changed = true
						// the change lands after the last read, so only the precondition sees it
						update(t, store, tc.target, func(o ctrlclient.Object) {
							o.SetAnnotations(map[string]string{"test.giantswarm.io/touched": testTrue})
						})
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			errorsBefore := counterValue(t, ErrorsTotal)

			res := reconcileOnce(c, tc.cluster, reconcileOptions{})

			if !changed {
				t.Fatal("expected the cleaner to try to delete the object")
			}
			if deleted(t, store, tc.target) {
				t.Error("expected nothing deleted: the object changed after the cleaner read it")
			}
			if counterValue(t, ErrorsTotal) != errorsBefore {
				t.Error("expected the conflict not to be counted as an error")
			}
			if name == "helm release" && (res.err != nil || res.requeueAfter == 0) {
				t.Errorf("expected the release to be checked again on a requeue, got error %v and requeue %s", res.err, res.requeueAfter)
			}
		})
	}
}
