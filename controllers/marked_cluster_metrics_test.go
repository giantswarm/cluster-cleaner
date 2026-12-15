package controllers

import (
	"fmt"
	"testing"
	"time"

	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func ignoreAnnotation(c *capi.Cluster) {
	c.Annotations[ignoreClusterDeletion] = testTrue
}

func fluxLabelled(c *capi.Cluster) {
	c.Labels[fluxLabel] = testKustomization
}

func keepUntilTomorrow(c *capi.Cluster) {
	c.Labels[keepUntil] = time.Now().AddDate(0, 0, 1).Format(keepUntilTimeLayout)
}

// A cluster the cleaner marked is counted as deleted already. Whatever keeps it from then
// on does not count it as ignored on every pass.
func TestMarkedClusterKeptByTopLevelRuleIsNotCountedAsIgnored(t *testing.T) {
	for name, keep := range map[string]func(*capi.Cluster){
		"ignore annotation set": ignoreAnnotation,
		"flux label":            fluxLabelled,
		"keep-until label":      keepUntilTomorrow,
	} {
		for _, marked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s marked=%v", name, marked), func(t *testing.T) {
				cluster := protectedCluster()
				cluster.Annotations = map[string]string{}
				if marked {
					cluster.Annotations[deletedByCleanerAnnotation] = markedAt()
				}
				keep(cluster)
				c := newKyvernoClient(cluster)
				ignored := counterValue(t, IgnoredTotal)

				reconcileWith(t, c, cluster, false)
				reconcileWith(t, c, cluster, false)

				want := 2.0
				if marked {
					want = 0
				}
				if got := counterValue(t, IgnoredTotal) - ignored; got != want {
					t.Errorf("marked=%v: expected deletion_ignored_total to grow by %v over two passes, grew by %v", marked, want, got)
				}
			})
		}
	}
}

func TestMarkedClusterWithRecreatedGitOpsReleaseIsNotCountedAsIgnored(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(map[string]string{fluxLabel: testKustomization})
	c := newKyvernoClient(cluster, hr)
	ignored := counterValue(t, IgnoredTotal)

	reconcileWith(t, c, cluster, false)

	if deleted(t, c, hr) {
		t.Fatal("expected the GitOps-managed release to be kept")
	}
	if got := counterValue(t, IgnoredTotal) - ignored; got != 0 {
		t.Errorf("expected a marked cluster not to count as ignored, grew by %v", got)
	}
}

func TestUnmarkedClusterWithGitOpsReleaseIsCountedAsIgnored(t *testing.T) {
	cluster := protectedCluster()
	hr := protectedHelmRelease(map[string]string{fluxLabel: testKustomization})
	c := newKyvernoClient(cluster, hr)
	ignored := counterValue(t, IgnoredTotal)

	reconcileWith(t, c, cluster, false)

	if got := counterValue(t, IgnoredTotal) - ignored; got != 1 {
		t.Errorf("expected an unmarked cluster to count as ignored once, grew by %v", got)
	}
}

func TestMarkedClusterWithRecreatedReleaseIsNotCountedAsSucceededAgain(t *testing.T) {
	cluster := protectedCluster()
	cluster.Annotations = map[string]string{deletedByCleanerAnnotation: markedAt()}
	hr := protectedHelmRelease(nil)
	c := newKyvernoClient(cluster, hr)
	succeeded := counterValue(t, SuccessTotal)

	reconcileWith(t, c, cluster, false)

	if !deleted(t, c, hr) {
		t.Fatal("expected the cleaner to delete the recreated release")
	}
	if got := counterValue(t, SuccessTotal) - succeeded; got != 0 {
		t.Errorf("expected a marked cluster not to count as succeeded again, grew by %v", got)
	}
}
