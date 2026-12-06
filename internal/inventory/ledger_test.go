package inventory

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

func observation(uid, name string) Observation {
	return Observation{PartialObjectMetadata: metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: name, Namespace: "work", Labels: map[string]string{"example": "original"}},
	}}
}

func TestLedgerTracksEventsAndBaseline(t *testing.T) {
	l := New("execution-a")
	at := time.Now()
	old, created := observation("old", "old"), observation("new", "new")
	if err := l.Seed(old, at); err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(watch.Added, created, at); err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(watch.Modified, created, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := l.ObserveMissing(corev1.ObjectReference{UID: created.UID}, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, ok := l.GetByUID(created.UID)
	if !ok || !got.Deleted || got.PresentBeforeExecution || !got.FirstSeen.Equal(at) || !got.LastSeen.Equal(at.Add(2*time.Second)) {
		t.Fatalf("unexpected new record: %+v", got)
	}
	baseline, ok := l.GetByUID(old.UID)
	if !ok || !baseline.PresentBeforeExecution || baseline.Deleted {
		t.Fatalf("unexpected baseline record: %+v", baseline)
	}
	if err := l.Observe(watch.Modified, created, at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, _ = l.GetByUID(created.UID)
	if !got.Deleted {
		t.Fatal("deleted UID became present")
	}
}

func TestLedgerReturnsDetachedRecords(t *testing.T) {
	l := New("execution-a")
	obj := observation("uid", "claim")
	obj.Relationships = []Relationship{{Target: corev1.ObjectReference{Kind: "Pod", Name: "source"}, Match: MatchByUniqueName}}
	if err := l.Observe(watch.Added, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.Labels["example"] = "changed-input"
	obj.Relationships[0].Target.Name = "changed-input"
	got, ok := l.GetByUID(obj.UID)
	if !ok || got.Labels["example"] != "original" || got.Relationships[0].Target.Name != "source" {
		t.Fatalf("input mutation changed record: %+v", got)
	}
	got.Labels["example"] = "changed-output"
	got.Relationships[0].Target.Name = "changed-output"
	again, _ := l.GetByUID(obj.UID)
	if again.Labels["example"] != "original" || again.Relationships[0].Target.Name != "source" {
		t.Fatalf("output mutation changed record: %+v", again)
	}
	if len(l.List()) != 1 || len(l.FindByName(obj.GroupVersionKind(), "work", "claim")) != 1 {
		t.Fatal("record missing from indexes")
	}
}

func TestLedgerValidatesIdentityAndEvents(t *testing.T) {
	l := New("execution-a")
	obj := observation("uid", "claim")
	if err := l.Observe(watch.Added, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.Name = "different"
	if err := l.Observe(watch.Modified, obj, time.Now()); err == nil {
		t.Fatal("identity change accepted")
	}
	if err := l.Observe(watch.Bookmark, obj, time.Now()); err == nil {
		t.Fatal("unexpected event accepted")
	}
	obj.UID = ""
	if err := l.Observe(watch.Added, obj, time.Now()); err == nil {
		t.Fatal("missing UID accepted")
	}
}

func TestLedgerRecordsCoverageGaps(t *testing.T) {
	l := New("execution-a")
	kind := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	l.RecordGap(kind, "list failed", nil)
	l.RecordGap(kind, "another error", nil)
	l.SetLookupGaps([]string{"lookup failed"})
	collections, lookups := l.CoverageGaps()
	if collections[kind] != "list failed" || len(lookups) != 1 || lookups[0] != "lookup failed" {
		t.Fatalf("unexpected gaps: %v %v", collections, lookups)
	}
	collections[kind] = "mutated"
	lookups[0] = "mutated"
	collections, lookups = l.CoverageGaps()
	if collections[kind] != "list failed" || lookups[0] != "lookup failed" {
		t.Fatal("gap copies changed ledger")
	}
}
