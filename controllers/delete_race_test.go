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

const (
	caseVintage     = "vintage cluster"
	caseHelmRelease = "helm release"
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

func hasAnnotation(obj ctrlclient.Object, key string) bool {
	_, ok := obj.GetAnnotations()[key]
	return ok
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
		caseVintage:        {vintage, []ctrlclient.Object{vintage}, vintage, isCluster},
		"leftover cluster": {leftover, []ctrlclient.Object{leftover}, leftover, isCluster},
		caseHelmRelease:    {withRelease, []ctrlclient.Object{withRelease, hr}, hr, isHelmRelease},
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
			if name == caseHelmRelease && (res.err != nil || res.requeueAfter == 0) {
				t.Errorf("expected the release to be checked again on a requeue, got error %v and requeue %s", res.err, res.requeueAfter)
			}
			// a vintage cluster has no requeue of its own: the error retries it with backoff
			if name == caseVintage && res.err == nil {
				t.Error("expected the conflict to be returned, so controller-runtime retries the vintage cluster")
			}
		})
	}
}

// staleCluster returns a client whose reads of the Cluster do not show the keep rules yet:
// a cache that has not seen them. Reads through the store, the API reader, show them.
func staleCluster(store ctrlclient.WithWatch, stale func(*capi.Cluster)) ctrlclient.Client {
	return interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if cluster, ok := obj.(*capi.Cluster); ok {
				stale(cluster)
			}
			return nil
		},
	})
}

func withoutKeepRules(cluster *capi.Cluster) {
	delete(cluster.Labels, keepUntil)
	delete(cluster.Annotations, ignoreClusterDeletion)
}

// A keep rule the cache has not seen must stop the cleaner before it removes the first
// label, or the cluster stays without the protection of the Kyverno policy. The pass reads
// the Cluster from the API server at its start, so the rule is seen there.
func TestDeleteRaceKeepRuleUnseenByCacheKeepsTheLabels(t *testing.T) {
	vintage := protectedCluster()
	vintage.Labels = protected(map[string]string{clusterOperatorVersion: testVintageVersion})
	addIgnore(vintage)
	leftover := protectedCluster()
	leftover.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt(), ignoreClusterDeletion: testTrue}
	withRelease := protectedCluster()
	addIgnore(withRelease)
	hr := protectedHelmRelease(nil)

	for name, tc := range map[string]struct {
		cluster *capi.Cluster
		objs    []ctrlclient.Object
	}{
		caseVintage:        {vintage, []ctrlclient.Object{vintage}},
		"leftover cluster": {leftover, []ctrlclient.Object{leftover}},
		caseHelmRelease:    {withRelease, []ctrlclient.Object{withRelease, hr}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newKyvernoClient(tc.objs...)
			cached := staleCluster(store, withoutKeepRules)
			seen := get(t, cached, tc.cluster).(*capi.Cluster)

			reconcileOnce(cached, seen, reconcileOptions{apiReader: store})

			for _, obj := range tc.objs {
				if deleted(t, store, obj) {
					t.Errorf("expected %T to be kept", obj)
				}
				if !hasPreventDeletion(t, store, obj) {
					t.Errorf("expected %T to keep its prevent-deletion label", obj)
				}
			}
		})
	}
}

func TestDeleteRaceReleaseDeletedBySomeoneElseInTheWindowIsNotAdopted(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	c := interceptor.NewClient(store, afterFirstPatch(isHelmRelease, func() {
		if err := store.Delete(context.TODO(), get(t, store, hr)); err != nil {
			t.Fatalf("unable to delete the release: %v", err)
		}
	}))

	res := reconcileOnce(c, cluster, reconcileOptions{})

	if res.err != nil {
		t.Errorf("expected no error, got %v", res.err)
	}
	if hasAnnotation(get(t, store, hr), releaseDeletedByCleanerAnnotation) {
		t.Error("expected the annotation to be taken off again: the cleaner stopped after annotating the release")
	}
	// the next pass must not adopt the deletion either
	reconcileOnce(store, get(t, store, cluster).(*capi.Cluster), reconcileOptions{})
	if markedByCleaner(get(t, store, cluster).(*capi.Cluster)) {
		t.Error("expected the Cluster not to be marked: someone else deleted the release")
	}
}

func TestDeleteRaceReleaseLabelledInTheWindowWhileSwitchedOffIsKept(t *testing.T) {
	cluster := protectedCluster()
	cluster.Labels = map[string]string{fluxHelmReleaseNameLabel: testName, fluxHelmReleaseNamespaceLabel: testNamespace}
	hr := protectedHelmRelease(nil)
	hr.Labels = nil
	store := newKyvernoClient(cluster, hr)
	reads := 0
	reader := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, ok := obj.(*helmv2.HelmRelease); ok {
				reads++
				// the release gets the label between the cleaner's two reads
				if reads == 2 {
					update(t, store, hr, func(o ctrlclient.Object) {
						o.SetLabels(protected(nil))
					})
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	errorsBefore := counterValue(t, ErrorsTotal)

	res := reconcileOnce(store, cluster, reconcileOptions{switchOff: true, apiReader: reader})

	if reads < 2 {
		t.Fatalf("expected the cleaner to read the release twice, read it %d times", reads)
	}
	if res.err != nil || counterValue(t, ErrorsTotal) != errorsBefore {
		t.Errorf("expected the release to be kept without an error, got %v", res.err)
	}
	if deleted(t, store, hr) {
		t.Error("expected the labelled release to be kept")
	}
}

// A release that is suspended between the cleaner's two reads is stopped before the
// cluster's objects lose their labels.
func TestDeleteRaceReleaseSuspendedBeforeAnyLabelIsRemovedKeepsTheLabels(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	reads := 0
	reader := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if isHelmRelease(obj) {
				reads++
				// the second read is the one before the first label is removed
				if reads == 2 {
					update(t, store, hr, suspend)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	reconcileOnce(store, cluster, reconcileOptions{apiReader: reader})

	if reads < 2 {
		t.Fatalf("expected the cleaner to read the release twice, read it %d times", reads)
	}
	if deleted(t, store, hr) {
		t.Error("expected the suspended release to be kept")
	}
	for _, obj := range []ctrlclient.Object{cluster, hr} {
		if !hasPreventDeletion(t, store, obj) {
			t.Errorf("expected %s to keep its label: the release was stopped before anything lost it", obj.GetName())
		}
	}
}

// A delete that conflicts because someone else deleted the release must not leave the
// cleaner's annotation behind: the next pass would take that deletion for its own.
func TestDeleteRaceConflictOnDeleteDoesNotLeaveTheAnnotation(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(nil)
	store := newKyvernoClient(cluster, hr)
	changed := false
	c := interceptor.NewClient(store, interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			if isHelmRelease(obj) && !changed {
				changed = true
				if err := store.Delete(ctx, get(t, store, hr)); err != nil {
					t.Fatalf("unable to delete the release: %v", err)
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	reconcileOnce(c, cluster, reconcileOptions{})

	if !changed {
		t.Fatal("expected the cleaner to try to delete the release")
	}
	if hasAnnotation(get(t, store, hr), releaseDeletedByCleanerAnnotation) {
		t.Error("expected the annotation to be taken off after the conflict")
	}
	reconcileOnce(store, get(t, store, cluster).(*capi.Cluster), reconcileOptions{})
	if markedByCleaner(get(t, store, cluster).(*capi.Cluster)) {
		t.Error("expected the next pass not to take someone else's deletion for its own")
	}
}
