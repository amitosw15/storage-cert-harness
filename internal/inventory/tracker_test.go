package inventory

import (
	"context"
	"crypto/sha256"
	"fmt"
	storagev1 "k8s.io/api/storage/v1"
	"os"
	"slices"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

func TestTrackerUsesNamespaceBaselineDespiteClockSkew(t *testing.T) {
	configMapKind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, namespaceKind, configMapKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	existing := fixtureObject(namespaceKind, "existing")
	api.Publish(t, watch.Added, existing)
	ns := fixtureObject(namespaceKind, "a")
	ex, err := tracker.Begin(t.Context(), "attempt-1", []string{existing.GetName(), ns.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	ns.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-5 * time.Second)))
	api.Publish(t, watch.Added, ns)
	child := fixtureObject(configMapKind, "a")
	api.Publish(t, watch.Added, child)

	s := ex.Confirm(t.Context())
	want := []string{string(child.GetUID()), string(ns.GetUID())}
	if got := uids(s.Survivors); !slices.Equal(got, want) || len(s.Gaps) != 0 {
		t.Fatalf("survivors %v, gaps %v; want %v and no gaps", got, s.Gaps, want)
	}
	api.Publish(t, watch.Deleted, child)
	api.Publish(t, watch.Deleted, ns)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err = ex.WaitForDeletion(ctx)
	if err != nil || len(s.Survivors) != 0 || !slices.Equal(uids(s.History), want) || len(s.Gaps) != 0 {
		t.Fatalf("after deletion: history %v, survivors %v, gaps %v, err %v", uids(s.History), uids(s.Survivors), s.Gaps, err)
	}
}

func TestTrackerTwoDisks(t *testing.T) {
	for _, podFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("scheduledFirst=", podFirst), func(t *testing.T) {
			kinds := []schema.GroupVersionKind{namespaceKind, podKind, claimKind, volumeKind, attachmentKind}
			api := NewTrackerTestAPI(t, kinds...)
			tracker, err := NewTracker(api.Kubeconfig())
			if err != nil {
				t.Fatal(err)
			}
			tracker.collections = api.collections
			ex, err := tracker.Begin(t.Context(), "attempt-1", []string{"namespace-a"})
			if err != nil {
				t.Fatal(err)
			}
			defer ex.Close()
			ns := fixtureObject(namespaceKind, "a")
			api.Publish(t, watch.Added, ns)
			foreign := fixtureObject(volumeKind, "foreign")
			api.Publish(t, watch.Added, foreign)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: ns.GetName(), UID: "pod"}, Spec: corev1.PodSpec{NodeName: "worker"}}
			pod.SetGroupVersionKind(podKind)
			var claims, pvs, attachments []apiObject
			for _, side := range []string{"a", "b"} {
				claim := fixtureObject(claimKind, side).(*corev1.PersistentVolumeClaim)
				claim.Namespace = ns.GetName()
				pv := fixtureObject(volumeKind, side).(*corev1.PersistentVolume)
				pv.Spec.ClaimRef.Namespace = claim.Namespace
				pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{VolumeHandle: side, Driver: "driver"}
				claims = append(claims, claim)
				pvs = append(pvs, pv)
				va := fixtureObject(attachmentKind, side).(*storagev1.VolumeAttachment)
				va.Name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte(side+"driverworker")))
				va.Spec.Attacher = "driver"
				va.Spec.NodeName = "worker"
				api.Publish(t, watch.Added, va)
				attachments = append(attachments, va)
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: side, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}}})
			}
			if podFirst {
				api.Publish(t, watch.Added, pod)
			}
			for i, claim := range claims {
				api.Publish(t, watch.Added, claim)
				api.Publish(t, watch.Added, pvs[i])
			}
			if !podFirst {
				api.Publish(t, watch.Added, pod)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool {
				ids := uids(ex.Confirm(ctx).Survivors)
				return slices.Contains(ids, string(attachments[0].GetUID())) && slices.Contains(ids, string(attachments[1].GetUID()))
			})
			api.Publish(t, watch.Deleted, pod)
			for i, claim := range claims {
				api.Publish(t, watch.Deleted, claim)
				api.Publish(t, watch.Deleted, pvs[i])
			}
			api.Publish(t, watch.Deleted, ns)
			for _, va := range attachments {
				api.Publish(t, watch.Deleted, va)
			}
			s, err := ex.WaitForDeletion(ctx)
			if err != nil || len(s.Survivors) != 0 || len(s.Gaps) != 0 || len(s.History) != 8 {
				t.Fatalf("cleanup %+v err=%v", s, err)
			}
			api.CheckScopedRequests(t)
		})
	}
}

func TestLiveTrackerBoundPV(t *testing.T) {
	config, sc := os.Getenv("TRACKER_TEST_KUBECONFIG"), os.Getenv("TRACKER_TEST_STORAGE_CLASS")
	if config == "" || sc == "" {
		t.Skip("set TRACKER_TEST_KUBECONFIG and TRACKER_TEST_STORAGE_CLASS")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	tr, err := NewTracker(config)
	if err != nil {
		t.Fatal(err)
	}
	tr.collections = []Collection{{claimKind, "persistentvolumeclaims"}, {podKind, "pods"}}
	name := fmt.Sprintf("tracker-test-%d", time.Now().UnixNano())
	ex, err := tr.Begin(ctx, name, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	create := func(obj apiObject) *unstructured.Unstructured {
		k := obj.GetObjectKind().GroupVersionKind()
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			t.Fatal(err)
		}
		c := ex.observer.tracker.resource(k)
		u := &unstructured.Unstructured{Object: raw}
		var made *unstructured.Unstructured
		if obj.GetNamespace() == "" {
			made, err = c.Create(ctx, u, metav1.CreateOptions{})
		} else {
			made, err = c.Namespace(obj.GetNamespace()).Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ExecutionLabel: name}}}
	ns.SetGroupVersionKind(namespaceKind)
	uid := create(ns).GetUID()
	del := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	namespaces := ex.observer.tracker.resource(namespaceKind)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := namespaces.Delete(ctx, name, del)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	})
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: name}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(sc), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}}}}
	claim.SetGroupVersionKind(claimKind)
	claimUID := create(claim).GetUID()
	var pvUID types.UID
	eventually(t, ctx, func() bool {
		for _, r := range ex.Snapshot().Survivors {
			if r.GroupVersionKind() == volumeKind {
				pvUID = r.UID
				return true
			}
		}
		return false
	})
	if err := namespaces.Delete(ctx, name, del); err != nil {
		t.Fatal(err)
	}
	s, err := ex.WaitForDeletion(ctx)
	if err != nil || len(s.Gaps) != 0 || len(s.Survivors) != 0 || !slices.Contains(uids(s.History), string(claimUID)) || !slices.Contains(uids(s.History), string(pvUID)) {
		t.Fatalf("cleanup: %+v %v", s, err)
	}
	t.Logf("confirmed namespace %s, claim %s, PV %s deleted", name, claimUID, pvUID)
}

// A claim may bind after teardown has begun; its PV then holds the gate independently.
func TestTrackerClaimBindsDuringCleanup(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ns := fixtureObject(namespaceKind, "a")
	ex, err := tracker.Begin(ctx, "attempt-1", []string{ns.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	api.Publish(t, watch.Added, ns)
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	pv := fixtureObject(volumeKind, "a")
	claim.Spec.VolumeName = ""
	api.Publish(t, watch.Added, claim)
	eventually(t, ctx, func() bool { return len(ex.Confirm(ctx).Survivors) == 2 })
	type result struct {
		snapshot Snapshot
		err      error
	}
	done := make(chan result, 1)
	go func() { s, err := ex.WaitForDeletion(ctx); done <- result{s, err} }()
	claim.Spec.VolumeName = pv.GetName()
	api.Publish(t, watch.Modified, claim)
	api.Publish(t, watch.Added, pv)
	api.WaitForRead(t, string(pv.GetUID()))
	api.Publish(t, watch.Deleted, claim)
	api.Publish(t, watch.Deleted, ns)
	eventually(t, ctx, func() bool { return slices.Equal(uids(ex.Confirm(ctx).Survivors), []string{string(pv.GetUID())}) })
	select {
	case got := <-done:
		t.Fatalf("cleanup released while PV was alive: %+v", got)
	default:
	}
	api.Publish(t, watch.Deleted, pv)
	select {
	case got := <-done:
		if got.err != nil || len(got.snapshot.Gaps) != 0 || len(got.snapshot.Survivors) != 0 || len(got.snapshot.History) != 3 {
			t.Fatalf("final cleanup: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	api.CheckScopedRequests(t)
}

func TestTrackerSharedSnapshotAndTemporaryClass(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, snapshotKind, contentKind, classKind, profileKind)
	tr, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tr.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ex, err := tr.Begin(ctx, "attempt-1", []string{"workload"})
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	if err := ex.TrackSnapshotNamespace("namespace-shared"); err != nil {
		t.Fatal(err)
	}
	foreign := fixtureObject(snapshotKind, "other")
	foreign.SetNamespace("namespace-shared")
	api.Publish(t, watch.Added, foreign)
	snap := fixtureObject(snapshotKind, "shared").(*snapshotv1.VolumeSnapshot)
	content := fixtureObject(contentKind, "shared")
	snap.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	snap.Status = &snapshotv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: ptr.To(content.GetName())}
	class := fixtureObject(classKind, "shared")
	profile := fixtureObject(profileKind, "shared")
	ex.TrackStorageClass(class.GetName())
	owned := []apiObject{snap, content, class, profile}
	for _, obj := range owned {
		api.Publish(t, watch.Added, obj)
	}
	eventually(t, ctx, func() bool { return len(ex.Confirm(ctx).Survivors) == len(owned) })
	for _, obj := range owned {
		api.Publish(t, watch.Deleted, obj)
	}
	s, err := ex.WaitForDeletion(ctx)
	if err != nil || len(s.Survivors) != 0 || len(s.History) != 4 || len(s.Gaps) != 0 {
		t.Fatalf("cleanup %+v err=%v", s, err)
	}
	api.CheckScopedRequests(t)
}
