package inventory

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

const baseline watch.EventType = "BASELINE"

// apiFixture retains live objects separately from immutable API event payloads.
type apiFixture struct {
	version int
	live    map[string]runtime.Object
	events  []watch.Event
}

func (f *apiFixture) publish(t *testing.T, event watch.EventType, obj apiObject) {
	t.Helper()
	if f.live == nil {
		f.live = map[string]runtime.Object{}
	}
	uid := string(obj.GetUID())
	if event == watch.Added && f.live[uid] != nil {
		t.Fatalf("duplicate fixture UID %s", uid)
	}
	if event == watch.Deleted && f.live[uid] == nil {
		t.Fatalf("delete missing fixture UID %s", uid)
	}
	f.version++
	obj.SetResourceVersion(strconv.Itoa(f.version))
	snapshot := obj.DeepCopyObject()
	f.live[uid] = snapshot
	if event == watch.Deleted {
		delete(f.live, uid)
	}
	f.events = append(f.events, watch.Event{Type: event, Object: snapshot})
}

func observe(t *testing.T, l *Ledger, ev watch.Event) {
	t.Helper()
	data, err := json.Marshal(ev.Object)
	if err != nil {
		t.Fatal(err)
	}
	o, err := Decode(ev.Object.GetObjectKind().GroupVersionKind(), data)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Type == baseline {
		err = l.Seed(o, time.Now())
	} else {
		err = l.Observe(ev.Type, o, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
}

var fixtureKinds = []schema.GroupVersionKind{
	schema.FromAPIVersionAndKind("v1", "Namespace"),
	schema.FromAPIVersionAndKind("kubevirt.io/v1", "VirtualMachine"),
	schema.FromAPIVersionAndKind("kubevirt.io/v1", "VirtualMachineInstance"),
	schema.FromAPIVersionAndKind("kubevirt.io/v1", "VirtualMachineInstanceMigration"),
	schema.FromAPIVersionAndKind("v1", "Pod"),
	schema.FromAPIVersionAndKind("v1", "Secret"),
	schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "DataVolume"),
	schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "DataSource"),
	schema.FromAPIVersionAndKind("v1", "PersistentVolumeClaim"),
	schema.FromAPIVersionAndKind("v1", "PersistentVolume"),
	schema.FromAPIVersionAndKind("storage.k8s.io/v1", "VolumeAttachment"),
	schema.FromAPIVersionAndKind("snapshot.kubevirt.io/v1beta1", "VirtualMachineSnapshot"),
	schema.FromAPIVersionAndKind("snapshot.kubevirt.io/v1beta1", "VirtualMachineSnapshotContent"),
	schema.FromAPIVersionAndKind("snapshot.storage.k8s.io/v1", "VolumeSnapshot"),
	schema.FromAPIVersionAndKind("snapshot.storage.k8s.io/v1", "VolumeSnapshotContent"),
	schema.FromAPIVersionAndKind("storage.k8s.io/v1", "StorageClass"),
	schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile"),
	schema.FromAPIVersionAndKind("v1", "ConfigMap"),
	schema.FromAPIVersionAndKind("v1", "ServiceAccount"),
}

func fixtureObject(r schema.GroupVersionKind, suffix string) apiObject {
	name := func(kind string) string { return strings.ToLower(kind) + "-" + suffix }
	uid := func(kind string) types.UID { return types.UID(kind + "-" + suffix) }
	ref := func(kind string) corev1.ObjectReference {
		return corev1.ObjectReference{Kind: kind, Name: name(kind), Namespace: name("Namespace"), UID: uid(kind)}
	}
	var obj apiObject = &metav1.PartialObjectMetadata{}
	namespace := name("Namespace")
	switch r.Kind {
	case "Namespace", "StorageClass":
		namespace = ""
		obj.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	case "StorageProfile":
		namespace = ""
		obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "storage.k8s.io/v1", Kind: "StorageClass", Name: name("StorageClass"), UID: uid("StorageClass")}})
	case "VolumeSnapshot":
		obj = &snapshotv1.VolumeSnapshot{}
	case "PersistentVolumeClaim":
		obj = &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{VolumeName: name("PersistentVolume")}}
	case "PersistentVolume":
		namespace = ""
		obj = &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{ClaimRef: ptr.To(ref("PersistentVolumeClaim"))}}
	case "VolumeSnapshotContent":
		namespace = ""
		obj = &snapshotv1.VolumeSnapshotContent{Spec: snapshotv1.VolumeSnapshotContentSpec{VolumeSnapshotRef: ref("VolumeSnapshot")}}
	case "VolumeAttachment":
		namespace = ""
		obj = &storagev1.VolumeAttachment{Spec: storagev1.VolumeAttachmentSpec{Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: ptr.To(name("PersistentVolume"))}}}
	case "Secret":
		obj = &corev1.Secret{StringData: map[string]string{"key": "secret-fixture-marker"}}
	}
	obj.GetObjectKind().SetGroupVersionKind(r)
	obj.SetName(name(r.Kind))
	if r.Kind == "StorageProfile" {
		obj.SetName(name("StorageClass"))
	}
	obj.SetNamespace(namespace)
	obj.SetUID(uid(r.Kind))
	return obj
}

func uids(records []Record) []string {
	ids := make([]string, len(records))
	for i, r := range records {
		ids[i] = string(r.UID)
	}
	return ids
}

type pairedWorkload struct {
	foreign, created, deleted        []apiObject
	history, survivors, expectedRows []string
}

func newPairedWorkload() pairedWorkload {
	var w pairedWorkload
	for _, kind := range fixtureKinds {
		foreign := fixtureObject(kind, "foreign")
		if foreign.GetLabels()[ExecutionLabel] != "" {
			foreign.SetLabels(map[string]string{ExecutionLabel: "other-attempt"})
		}
		w.foreign = append(w.foreign, foreign)
		for _, side := range []string{"a", "b"} {
			obj := fixtureObject(kind, side)
			w.created = append(w.created, obj)
			id := string(obj.GetUID())
			w.history = append(w.history, id)
			state := "present"
			if side == "a" {
				w.deleted = append(w.deleted, obj)
				state = "deleted"
			} else {
				w.survivors = append(w.survivors, id)
			}
			w.expectedRows = append(w.expectedRows, strings.Join([]string{kind.Kind, obj.GetNamespace(), obj.GetName(), id, state}, "\t"))
		}
	}
	slices.Reverse(w.deleted)
	slices.Sort(w.history)
	slices.Sort(w.survivors)
	slices.Sort(w.expectedRows)
	return w
}

func TestPairedObjects(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	w := newPairedWorkload()
	f.publish(t, baseline, fixtureObject(namespaceKind, "existing"))
	for _, obj := range slices.Concat(w.foreign, w.created) {
		f.publish(t, watch.Added, obj)
	}
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	if got := uids(l.Snapshot().Survivors); !slices.Equal(got, w.history) {
		t.Fatalf("after create: %v", got)
	}
	time.Sleep(10 * time.Second)
	firstDelete := len(f.events)
	for _, obj := range w.deleted {
		f.publish(t, watch.Deleted, obj)
	}
	for _, ev := range f.events[firstDelete:] {
		if ev.Object.GetObjectKind().GroupVersionKind().Kind == "Namespace" {
			before := uids(l.Snapshot().Survivors)
			if len(before) != len(w.survivors)+1 || !slices.Contains(before, "Namespace-a") {
				t.Fatalf("child deletion before namespace deletion: %v", before)
			}
		}
		observe(t, l, ev)
	}
	s := l.Snapshot()
	if !slices.Equal(uids(s.History), w.history) || !slices.Equal(uids(s.Survivors), w.survivors) || len(s.Gaps) > 0 {
		t.Fatalf("history %v, survivors %v, gaps %v", uids(s.History), uids(s.Survivors), s.Gaps)
	}
	for _, id := range w.history {
		_, live := f.live[id]
		if live != slices.Contains(w.survivors, id) {
			t.Fatalf("incorrect mock cluster state for %s", id)
		}
	}
	var report strings.Builder
	if err := s.WriteReport(&report); err != nil {
		t.Fatal(err)
	}
	t.Logf("mock TR finished\n%s", report.String())
	header, body, _ := strings.Cut(report.String(), "\n")
	if header != "created=38 deleted=19 present=19 gaps=0" {
		t.Fatalf("unexpected totals: %s", header)
	}
	rows := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	slices.Sort(rows)
	if !slices.Equal(rows, w.expectedRows) {
		t.Fatalf("finish report rows differ\ngot %q\nwant %q", rows, w.expectedRows)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret-fixture-marker") {
		t.Fatal("ledger retained secret payload")
	}
}

func TestRecoverAfterParentDeletion(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	for _, r := range fixtureKinds {
		f.publish(t, watch.Added, fixtureObject(r, "a"))
	}
	for _, r := range fixtureKinds {
		switch r.Kind {
		case "VirtualMachine", "PersistentVolumeClaim", "VolumeSnapshot":
			f.publish(t, watch.Deleted, fixtureObject(r, "a"))
		}
	}
	// Delay the PV and snapshot content collections until both source objects are gone.
	var delayed []watch.Event
	for _, ev := range f.events {
		switch ev.Object.GetObjectKind().GroupVersionKind().Kind {
		case "PersistentVolume", "VolumeSnapshotContent":
			delayed = append(delayed, ev)
		default:
			observe(t, l, ev)
		}
	}
	for _, kind := range []string{"VirtualMachine", "VolumeSnapshot", "PersistentVolumeClaim"} {
		if f.live[kind+"-a"] != nil {
			t.Fatalf("parent %s is still present", kind)
		}
	}
	for _, ev := range delayed {
		observe(t, l, ev)
	}
	s := l.Snapshot()
	for _, kind := range []string{"VolumeAttachment", "VolumeSnapshotContent", "PersistentVolume", "DataVolume"} {
		if !slices.Contains(uids(s.Survivors), kind+"-a") {
			t.Errorf("missing surviving %s", kind)
		}
	}
}

func assertChain(t *testing.T, ledger *Ledger, wantEvidence map[string]string, deleted ...string) {
	t.Helper()
	s := ledger.Snapshot()
	if len(s.Gaps) != 0 {
		t.Errorf("unexpected observation gaps: %v", s.Gaps)
	}
	gotEvidence := make(map[string]string)
	for _, record := range s.History {
		id := string(record.UID)
		gotEvidence[id] = record.Evidence
		if record.Deleted != slices.Contains(deleted, id) {
			t.Errorf("%s: deleted=%t", id, record.Deleted)
		}
	}
	if len(s.History) != len(wantEvidence) || !maps.Equal(gotEvidence, wantEvidence) {
		t.Errorf("history evidence: got %v, want %v", gotEvidence, wantEvidence)
	}
	var wantLive []string
	for id := range wantEvidence {
		if !slices.Contains(deleted, id) {
			wantLive = append(wantLive, id)
		}
	}
	slices.Sort(wantLive)
	if got := uids(s.Survivors); !slices.Equal(got, wantLive) {
		t.Errorf("survivors: got %v, want %v", got, wantLive)
	}
}

func TestStorageChainWithMissingThenDeletedClaim(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	ns := fixtureObject(namespaceKind, "a")
	pvc := fixtureObject(claimKind, "a")
	pv := fixtureObject(volumeKind, "a")
	va := fixtureObject(attachmentKind, "a")
	for _, obj := range []apiObject{ns, pv, va} {
		f.publish(t, watch.Added, obj)
	}
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	assertChain(t, l, map[string]string{"Namespace-a": "execution label"})

	next := len(f.events)
	f.publish(t, watch.Added, pvc)
	f.publish(t, watch.Deleted, pvc)
	f.publish(t, watch.Deleted, va)
	for _, ev := range f.events[next:] {
		observe(t, l, ev)
	}
	assertChain(t, l, map[string]string{
		"Namespace-a":             "execution label",
		"PersistentVolumeClaim-a": "namespace Namespace-a",
		"PersistentVolume-a":      "binding PersistentVolumeClaim-a",
		"VolumeAttachment-a":      "binding PersistentVolume-a",
	}, "PersistentVolumeClaim-a", "VolumeAttachment-a")
}

func TestPVReboundAfterClaimDeletion(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	claim := fixtureObject(claimKind, "a")
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	for _, obj := range []apiObject{fixtureObject(namespaceKind, "a"), claim, pv, fixtureObject(attachmentKind, "a")} {
		f.publish(t, watch.Added, obj)
	}
	f.publish(t, watch.Deleted, claim)

	otherNamespace := fixtureObject(namespaceKind, "b")
	otherNamespace.SetLabels(map[string]string{ExecutionLabel: "other-attempt"})
	otherClaim := fixtureObject(claimKind, "b")
	f.publish(t, watch.Added, otherNamespace)
	f.publish(t, watch.Added, otherClaim)
	pv.Spec.ClaimRef = &corev1.ObjectReference{
		Name: otherClaim.GetName(), Namespace: otherClaim.GetNamespace(), UID: otherClaim.GetUID(),
	}
	f.publish(t, watch.Modified, pv)
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	assertChain(t, l, map[string]string{
		"Namespace-a":             "execution label",
		"PersistentVolumeClaim-a": "namespace Namespace-a",
		"PersistentVolume-a":      "binding PersistentVolumeClaim-a",
		"VolumeAttachment-a":      "binding PersistentVolume-a",
	}, "PersistentVolumeClaim-a")
}

func TestBrokenChainAcrossExecutions(t *testing.T) {
	first, second := New("attempt-1"), New("attempt-2")
	nsA, nsB := fixtureObject(namespaceKind, "a"), fixtureObject(namespaceKind, "b")
	nsB.SetLabels(map[string]string{ExecutionLabel: "attempt-2"})
	claimA, claimB := fixtureObject(claimKind, "a"), fixtureObject(claimKind, "b")
	pvA, pvB := fixtureObject(volumeKind, "a"), fixtureObject(volumeKind, "b")

	// These cluster-scoped test resources model a shared dependent and its child.
	dependent := func(name string, parents ...apiObject) *metav1.PartialObjectMetadata {
		obj := &metav1.PartialObjectMetadata{
			TypeMeta:   metav1.TypeMeta{APIVersion: "example.test/v1", Kind: "Dependent"},
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
		}
		for _, p := range parents {
			gvk := p.GetObjectKind().GroupVersionKind()
			obj.OwnerReferences = append(obj.OwnerReferences, metav1.OwnerReference{
				APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind, Name: p.GetName(), UID: p.GetUID(),
			})
		}
		return obj
	}
	shared := dependent("shared", pvA, pvB)
	leaf := dependent("leaf", shared)
	var f apiFixture
	// Both executions see the same events. Only the second PV is ever created.
	for _, obj := range []apiObject{nsA, nsB, claimA, claimB, leaf, shared, pvB} {
		f.publish(t, watch.Added, obj)
	}
	for _, ev := range f.events {
		observe(t, first, ev)
		observe(t, second, ev)
	}
	assertChain(t, first, map[string]string{
		"Namespace-a":             "execution label",
		"PersistentVolumeClaim-a": "namespace Namespace-a",
	})
	assertChain(t, second, map[string]string{
		"Namespace-b":             "execution label",
		"PersistentVolumeClaim-b": "namespace Namespace-b",
		"PersistentVolume-b":      "binding PersistentVolumeClaim-b",
		"shared":                  "owner PersistentVolume-b",
		"leaf":                    "owner shared",
	})
}

func TestAmbiguousPVAndPreExistingObjects(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	for _, r := range fixtureKinds {
		obj := fixtureObject(r, "a")
		f.publish(t, watch.Added, obj)
		observe(t, l, f.events[len(f.events)-1])
		if r.Kind == "PersistentVolume" {
			f.publish(t, watch.Deleted, obj)
			observe(t, l, f.events[len(f.events)-1])
			obj.SetUID("replacement")
			obj.(*corev1.PersistentVolume).Spec.ClaimRef = nil
			f.publish(t, watch.Added, obj)
			observe(t, l, f.events[len(f.events)-1])
		}
	}
	for _, r := range fixtureKinds[:2] {
		f.publish(t, watch.Added, fixtureObject(r, "preexisting"))
		ev := f.events[len(f.events)-1]
		ev.Type = baseline
		observe(t, l, ev)
	}
	s := l.Snapshot()
	if len(s.Gaps) != 1 || !strings.Contains(s.Gaps[0], "VolumeAttachment") {
		t.Fatalf("gaps: %v", s.Gaps)
	}
	for _, id := range uids(s.Survivors) {
		if strings.Contains(id, "preexisting") || id == "replacement" || id == "VolumeAttachment-a" {
			t.Fatalf("unexpected survivor: %s", id)
		}
	}
}

func TestAttachmentBecomesAmbiguousWhenReplacementPVArrivesLate(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	pv := fixtureObject(volumeKind, "a")
	f.publish(t, watch.Added, fixtureObject(namespaceKind, "a"))
	f.publish(t, watch.Added, fixtureObject(claimKind, "a"))
	f.publish(t, watch.Added, pv)
	f.publish(t, watch.Deleted, pv)
	for _, ev := range f.events {
		observe(t, l, ev)
	}

	replacement := fixtureObject(volumeKind, "b")
	replacement.SetName(pv.GetName())
	f.publish(t, watch.Added, replacement)
	replacementEvent := f.events[len(f.events)-1]
	f.publish(t, watch.Added, fixtureObject(attachmentKind, "a"))
	// The attachment watch delivers its event before the PV watch delivers the replacement.
	observe(t, l, f.events[len(f.events)-1])
	assertChain(t, l, map[string]string{
		"Namespace-a":             "execution label",
		"PersistentVolumeClaim-a": "namespace Namespace-a",
		"PersistentVolume-a":      "binding PersistentVolumeClaim-a",
		"VolumeAttachment-a":      "binding PersistentVolume-a",
	}, "PersistentVolume-a")

	observe(t, l, replacementEvent)
	s := l.Snapshot()
	if got := uids(s.History); !slices.Equal(got, []string{"Namespace-a", "PersistentVolume-a", "PersistentVolumeClaim-a"}) {
		t.Errorf("history after PV name reuse: %v", got)
	}
	if got := uids(s.Survivors); !slices.Equal(got, []string{"Namespace-a", "PersistentVolumeClaim-a"}) {
		t.Errorf("survivors after PV name reuse: %v", got)
	}
	if !slices.Equal(s.Gaps, []string{"VolumeAttachment volumeattachment-a (VolumeAttachment-a): ambiguous identity"}) {
		t.Errorf("expected an ambiguity for the attachment, got %v", s.Gaps)
	}
}

func TestTerminatingIsPresent(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	r := fixtureKinds[0]
	obj := fixtureObject(r, "a")
	f.publish(t, watch.Added, obj)
	obj.SetDeletionTimestamp(ptr.To(metav1.Now()))
	obj.SetFinalizers([]string{"test.example/hold"})
	f.publish(t, watch.Modified, obj)
	for _, ev := range f.events {
		observe(t, l, ev)
	}
	s := l.Snapshot()
	if len(s.Survivors) != 1 {
		t.Fatal(s)
	}
	got := s.Survivors[0]
	if got.DeletionTimestamp == nil || !slices.Equal(got.Finalizers, []string{"test.example/hold"}) || got.ResourceVersion != strconv.Itoa(f.version) {
		t.Fatal(got)
	}
}

func TestLostPVHistory(t *testing.T) {
	var f apiFixture
	l := New("attempt-1")
	for _, r := range fixtureKinds {
		f.publish(t, watch.Added, fixtureObject(r, "a"))
		observe(t, l, f.events[len(f.events)-1])
		if r.Kind == "PersistentVolume" {
			l.MarkGap(r, "resource version expired")
		}
	}
	s := l.Snapshot()
	if slices.Contains(uids(s.Survivors), "VolumeAttachment-a") || !slices.Contains(uids(s.Survivors), "PersistentVolume-a") || len(s.Gaps) != 2 {
		t.Fatalf("survivors %v, gaps %v", uids(s.Survivors), s.Gaps)
	}
}

func TestGapPreservesConfirmedSurvivors(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	for _, r := range fixtureKinds {
		f.publish(t, watch.Added, fixtureObject(r, "a"))
		observe(t, l, f.events[len(f.events)-1])
	}
	before := uids(l.Snapshot().Survivors)
	l.MarkGap(fixtureKinds[0], "namespace history expired")
	s := l.Snapshot()
	if !slices.Equal(uids(s.Survivors), before) || len(s.Gaps) != 1 {
		t.Fatalf("survivors %v, gaps %v", uids(s.Survivors), s.Gaps)
	}
}

func TestNamespacedOwnerAfterNamespaceGap(t *testing.T) {
	l := New("attempt-1")
	var f apiFixture
	ns := fixtureObject(namespaceKind, "a")
	vmKind := schema.FromAPIVersionAndKind("kubevirt.io/v1", "VirtualMachine")
	vm := fixtureObject(vmKind, "a")
	for _, obj := range []apiObject{ns, vm} {
		f.publish(t, watch.Added, obj)
		observe(t, l, f.events[len(f.events)-1])
	}
	l.MarkGap(namespaceKind, "namespace history expired")

	ref := *metav1.NewControllerRef(vm, vmKind)
	vmiKind := vmKind.GroupVersion().WithKind("VirtualMachineInstance")
	validVMI := fixtureObject(vmiKind, "valid")
	pod := fixtureObject(podKind, "a")
	pod.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(validVMI, vmiKind)})
	f.publish(t, watch.Added, pod)
	observe(t, l, f.events[len(f.events)-1])
	if got := uids(l.Snapshot().Survivors); slices.Contains(got, string(pod.GetUID())) {
		t.Fatalf("attributed pod before observing its owner: %v", got)
	}
	wrongUID, wrongGroup := ref, ref
	wrongUID.UID = "replacement"
	wrongGroup.APIVersion = "other.test/v1"
	for _, tc := range []struct {
		name, namespace string
		ref             metav1.OwnerReference
	}{
		{"valid", ns.GetName(), ref},
		{"different-uid", ns.GetName(), wrongUID},
		{"different-namespace", "other", ref},
		{"different-group", ns.GetName(), wrongGroup},
	} {
		vmi := fixtureObject(vmiKind, tc.name)
		vmi.SetNamespace(tc.namespace)
		vmi.SetOwnerReferences([]metav1.OwnerReference{tc.ref})
		f.publish(t, watch.Added, vmi)
		observe(t, l, f.events[len(f.events)-1])
	}
	s := l.Snapshot()
	want := []string{"Namespace-a", "Pod-a", "VirtualMachine-a", "VirtualMachineInstance-valid"}
	if !slices.Equal(uids(s.History), want) || !slices.Equal(uids(s.Survivors), want) {
		t.Fatalf("history %v, survivors %v, want %v", uids(s.History), uids(s.Survivors), want)
	}
	wantEvidence := map[types.UID]string{
		validVMI.GetUID(): "owner VirtualMachine-a",
		pod.GetUID():      "owner VirtualMachineInstance-valid",
	}
	for _, child := range s.Survivors {
		expected, ok := wantEvidence[child.UID]
		if ok && (child.Evidence != expected || child.NamespaceUID != ns.GetUID()) {
			t.Errorf("%s evidence %q, namespace UID %q", child.UID, child.Evidence, child.NamespaceUID)
		}
	}
	if !slices.Contains(s.Gaps, namespaceKind.String()+": namespace history expired") {
		t.Errorf("namespace watch gap missing: %v", s.Gaps)
	}
}

func TestUnrelatedAPIGroupCannotStandInForCoreNamespace(t *testing.T) {
	var f apiFixture
	ledger := New("attempt-1")
	impostor := fixtureObject(schema.GroupVersionKind{Group: "example.test", Version: "v1", Kind: "Namespace"}, "a")
	impostor.SetUID("custom-namespace")
	f.publish(t, watch.Added, impostor)
	f.publish(t, watch.Added, fixtureObject(corev1.SchemeGroupVersion.WithKind("Pod"), "a"))
	for _, event := range f.events {
		observe(t, ledger, event)
	}
	if got := uids(ledger.Snapshot().Survivors); !slices.Equal(got, []string{"custom-namespace"}) {
		t.Fatalf("wrong attribution across API groups: %v", got)
	}
}
