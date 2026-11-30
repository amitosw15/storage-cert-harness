package inventory

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

func TestToolNamespaceAttributesStorageToItsAttempt(t *testing.T) {
	var f apiFixture
	for _, attempt := range []string{"a", "b"} {
		ns := fixtureObject(namespaceKind, attempt)
		key := "virtbench.portworx.com/run-id"
		if attempt == "b" {
			key = "kube-burner.io/uuid"
		}
		ns.SetLabels(map[string]string{key: attempt})
		f.publish(t, watch.Added, ns)
		f.publish(t, watch.Deleted, ns)
		f.publish(t, watch.Added, fixtureObject(claimKind, attempt))
		f.publish(t, watch.Added, fixtureObject(volumeKind, attempt))
	}
	for _, attempt := range []string{"a", "b"} {
		l := New(attempt)
		for _, ev := range f.events {
			observe(t, l, ev)
		}
		s := l.Snapshot()
		want := []string{"PersistentVolume-" + attempt, "PersistentVolumeClaim-" + attempt}
		if !slices.Equal(uids(s.Survivors), want) || !slices.Equal(uids(s.History), append([]string{"Namespace-" + attempt}, want...)) {
			t.Fatalf("attempt %s: history=%v survivors=%v", attempt, uids(s.History), uids(s.Survivors))
		}
	}
}

func TestStorageRelationships(t *testing.T) {
	for _, tc := range []struct {
		name             string
		source, target   schema.GroupVersionKind
		withoutTargetUID bool
		wantAttributed   bool
	}{
		{"PV matches claim UID", volumeKind, claimKind, false, true},
		{"PV refuses claim name alone", volumeKind, claimKind, true, false},
		{"snapshot content matches snapshot UID", contentKind, snapshotKind, false, true},
		{"snapshot content refuses snapshot name alone", contentKind, snapshotKind, true, false},
		{"attachment matches unique PV name", attachmentKind, volumeKind, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f apiFixture
			l := New("attempt-1")
			source := fixtureObject(tc.source, "a")
			if tc.withoutTargetUID {
				switch o := source.(type) {
				case *corev1.PersistentVolume:
					o.Spec.ClaimRef.UID = ""
				case *snapshotv1.VolumeSnapshotContent:
					o.Spec.VolumeSnapshotRef.UID = ""
				}
			}
			target := fixtureObject(tc.target, "a")
			if target.GetNamespace() == "" {
				target.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
			}
			f.publish(t, watch.Added, source)
			f.publish(t, watch.Added, target)
			f.publish(t, watch.Added, fixtureObject(namespaceKind, "a"))
			for _, ev := range f.events {
				observe(t, l, ev)
			}
			got := uids(l.Snapshot().Survivors)
			if !slices.Contains(got, string(target.GetUID())) {
				t.Fatalf("missing target: %v", got)
			}
			if slices.Contains(got, string(source.GetUID())) != tc.wantAttributed {
				t.Fatalf("unexpected source attribution: %v", got)
			}
		})
	}
}

func TestPodConsumesSeveralClaims(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	ns := fixtureObject(namespaceKind, "a")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "guest", UID: "pod", Namespace: ns.GetName()}}
	pod.SetGroupVersionKind(podKind)
	for _, volume := range []struct{ name, claim string }{{"root", "disk"}, {"log", "journal"}, {"data", "shared"}, {"second-root", "disk"}} {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: volume.name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: volume.claim}}})
	}
	f.publish(t, watch.Added, ns)
	f.publish(t, watch.Added, pod)
	f.publish(t, watch.Deleted, pod)
	for _, name := range []string{"shared", "disk", "journal"} {
		claim := fixtureObject(claimKind, name)
		claim.SetName(name)
		claim.SetNamespace(ns.GetName())
		event := watch.Added
		if name == "shared" {
			event = baseline
		}
		f.publish(t, event, claim)
	}
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	s := l.Snapshot()
	if !slices.Equal(uids(s.Survivors), []string{"Namespace-a", "PersistentVolumeClaim-disk", "PersistentVolumeClaim-journal"}) || len(s.History) != 4 {
		t.Fatalf("unexpected history %v or survivors %v", uids(s.History), uids(s.Survivors))
	}
	for _, r := range s.History {
		if r.UID != "pod" {
			continue
		}
		got := map[string]types.UID{}
		for _, ref := range r.Consumes {
			got[ref.Name] = ref.UID
		}
		want := map[string]types.UID{"disk": "PersistentVolumeClaim-disk", "journal": "PersistentVolumeClaim-journal", "shared": "PersistentVolumeClaim-shared"}
		if !r.Deleted || len(r.Consumes) != 3 || !maps.Equal(got, want) {
			t.Fatalf("deleted=%t consumes=%v", r.Deleted, r.Consumes)
		}
	}
	var out strings.Builder
	if err := s.WriteReport(&out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"disk", "journal", "shared"} {
		if strings.Count(out.String(), "uses=PersistentVolumeClaim/"+ns.GetName()+"/"+name) != 1 {
			t.Fatalf("unexpected report: %s", out.String())
		}
	}
}

func TestMultipleOwnerReferences(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	sc := fixtureObject(storagev1.SchemeGroupVersion.WithKind("StorageClass"), "a")
	child := fixtureObject(schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile"), "a")
	refs := append([]metav1.OwnerReference{{UID: "unrelated", Kind: "StorageClass", Name: "shared", APIVersion: "storage.k8s.io/v1"}}, child.GetOwnerReferences()...)
	child.SetOwnerReferences(refs)
	f.publish(t, watch.Added, child)
	f.publish(t, watch.Added, sc)
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	if s := l.Snapshot(); !slices.Equal(uids(s.Survivors), []string{"StorageClass-a", "StorageProfile-a"}) || len(s.Survivors[1].OwnerReferences) != 2 {
		t.Fatal(s)
	}
}

func TestFromObjectMatchesWireInventory(t *testing.T) {
	for _, kind := range fixtureKinds {
		t.Run(kind.Kind, func(t *testing.T) {
			source := fixtureObject(kind, "a")
			if kind == podKind {
				pod := &corev1.Pod{ObjectMeta: *meta.AsPartialObjectMetadata(source).ObjectMeta.DeepCopy()}
				pod.SetGroupVersionKind(kind)
				source = pod
				for _, claim := range []string{"root", "logs"} {
					pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}})
				}
			}
			wire, err := json.Marshal(source)
			if err != nil {
				t.Fatal(err)
			}
			want, err := Decode(kind, wire)
			if err != nil {
				t.Fatal(err)
			}
			fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(source)
			if err != nil {
				t.Fatal(err)
			}
			dynamic := &unstructured.Unstructured{Object: fields}
			source.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
			for _, input := range []runtime.Object{source, dynamic} {
				got, err := FromObject(kind, input)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(want, got) {
					t.Fatalf("%T: want %#v, got %#v", input, want, got)
				}
				if kind == podKind {
					var claims []string
					for _, link := range got.relationships {
						claims = append(claims, link.target.Name)
					}
					if !slices.Contains(claims, "root") || !slices.Contains(claims, "logs") {
						t.Fatalf("missing mounted claims in %v", claims)
					}
				}
			}
		})
	}
}

func TestFromObjectSecretRetainsIndependentMetadata(t *testing.T) {
	kind := corev1.SchemeGroupVersion.WithKind("Secret")
	source := fixtureObject(kind, "a").(*corev1.Secret)
	source.SetLabels(map[string]string{ExecutionLabel: "attempt-1", "extra": "private-marker"})
	source.SetAnnotations(map[string]string{"last-applied": "private-marker"})
	source.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "private-marker"}})
	source.SetOwnerReferences([]metav1.OwnerReference{{UID: "parent"}})
	source.SetFinalizers([]string{"hold"})
	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []apiObject{&unstructured.Unstructured{Object: fields}, source} {
		got, err := FromObject(kind, input)
		if err != nil {
			t.Fatal(err)
		}
		if got.ExecutionID != "attempt-1" || got.Labels != nil || got.ManagedFields != nil || got.Annotations != nil {
			t.Fatalf("unexpected retained metadata for %T", input)
		}
		data, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "secret-fixture-marker") || strings.Contains(string(data), "private-marker") {
			t.Fatalf("retained secret fields for %T", input)
		}
		if input.GetAnnotations()["last-applied"] != "private-marker" {
			t.Fatal("projection modified input")
		}
		owners := input.GetOwnerReferences()
		owners[0].UID = "changed"
		input.SetOwnerReferences(owners)
		finalizers := input.GetFinalizers()
		finalizers[0] = "changed"
		input.SetFinalizers(finalizers)
		if got.OwnerReferences[0].UID != "parent" || got.Finalizers[0] != "hold" {
			t.Fatal("retained mutable input metadata")
		}
	}
}

func TestFromObjectRejectsInvalidInputs(t *testing.T) {
	wrongKind := fixtureObject(volumeKind, "a")
	var nilPod *corev1.Pod
	untyped := fixtureObject(claimKind, "a")
	untyped.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
	for _, input := range []runtime.Object{nil, nilPod, wrongKind, untyped, &corev1.Pod{}, &unstructured.Unstructured{}} {
		if _, err := FromObject(podKind, input); err == nil {
			t.Errorf("accepted invalid %T", input)
		}
	}
}

func TestHarnessSnapshotInSharedNamespace(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	ns := fixtureObject(namespaceKind, "shared")
	f.publish(t, baseline, ns)
	snapshot := fixtureObject(snapshotKind, "shared")
	snapshot.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	f.publish(t, watch.Added, snapshot)
	f.publish(t, watch.Added, fixtureObject(contentKind, "shared"))
	for _, event := range f.events {
		observe(t, l, event)
	}
	if got := uids(l.Snapshot().Survivors); !slices.Equal(got, []string{"VolumeSnapshot-shared", "VolumeSnapshotContent-shared"}) {
		t.Fatalf("survivors = %v", got)
	}
}
