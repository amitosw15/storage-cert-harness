package inventory

import (
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func observation(uid, name string) Observation {
	return Observation{ResourceMetadata: ResourceMetadata{Resource: core.Resource{Source: "example", APIVersion: "v1", Kind: "PersistentVolumeClaim", UID: uid, Name: name, Namespace: "work"}, Labels: map[string]string{"example": "original"}}}
}

func TestLedgerTracksEventsAndBaseline(t *testing.T) {
	l := New("execution-a")
	at := time.Now()
	old, created := observation("old", "old"), observation("new", "new")
	if err := l.Seed(old, at); err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(ResourceUpdated, old, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(ResourceAdded, created, at); err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(ResourceUpdated, created, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := l.ObserveMissingResource(created.Source, created.UID, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, ok := l.GetByID(created.Source, created.UID)
	if !ok || !got.Deleted || got.PresentBeforeExecution || !got.FirstSeen.Equal(at) || !got.LastSeen.Equal(at.Add(2*time.Second)) {
		t.Fatalf("unexpected new record: %+v", got)
	}
	baseline, ok := l.GetByID(old.Source, old.UID)
	if !ok || !baseline.PresentBeforeExecution || baseline.Deleted {
		t.Fatalf("unexpected baseline record: %+v", baseline)
	}
	if err := l.Observe(ResourceDeleted, old, at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	baseline, ok = l.GetByID(old.Source, old.UID)
	if !ok || !baseline.PresentBeforeExecution || !baseline.Deleted {
		t.Fatalf("lost baseline after deletion: %+v", baseline)
	}
	if err := l.Observe(ResourceUpdated, created, at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	got, _ = l.GetByID(created.Source, created.UID)
	if !got.Deleted {
		t.Fatal("deleted UID became present")
	}
}

func TestLedgerReturnsDetachedRecords(t *testing.T) {
	l := New("execution-a")
	obj := observation("uid", "claim")
	obj.Relationships = []Relationship{{Target: core.Resource{Kind: "Pod", Name: "source"}, Match: MatchByUniqueName}}
	if err := l.Observe(ResourceAdded, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.Labels["example"] = "changed-input"
	obj.Relationships[0].Target.Name = "changed-input"
	got, ok := l.GetByID(obj.Source, obj.UID)
	if !ok || got.Labels["example"] != "original" || got.Relationships[0].Target.Name != "source" {
		t.Fatalf("input mutation changed record: %+v", got)
	}
	got.Labels["example"] = "changed-output"
	got.Relationships[0].Target.Name = "changed-output"
	again, _ := l.GetByID(obj.Source, obj.UID)
	if again.Labels["example"] != "original" || again.Relationships[0].Target.Name != "source" {
		t.Fatalf("output mutation changed record: %+v", again)
	}
	if len(l.List()) != 1 || len(l.FindByName(ResourceKind{Source: obj.Source, APIVersion: obj.APIVersion, Kind: obj.Kind}, "work", "claim")) != 1 {
		t.Fatal("record missing from indexes")
	}
}

func TestLedgerValidatesIdentityAndEvents(t *testing.T) {
	l := New("execution-a")
	obj := observation("uid", "claim")
	if err := l.Observe(ResourceAdded, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.Name = "different"
	if err := l.Observe(ResourceUpdated, obj, time.Now()); err == nil {
		t.Fatal("identity change accepted")
	}
	if err := l.Observe(ResourceEventType("BOOKMARK"), obj, time.Now()); err == nil {
		t.Fatal("unexpected event accepted")
	}
	obj.UID = ""
	if err := l.Observe(ResourceAdded, obj, time.Now()); err == nil {
		t.Fatal("missing UID accepted")
	}
}

func TestLedgerRecordsCoverageGaps(t *testing.T) {
	l := New("execution-a")
	kind := ResourceKind{Source: "kubernetes", APIVersion: "v1", Kind: "Pod"}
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

func TestLedgerStoresFeatureResources(t *testing.T) {
	ledger := New("attempt")
	resource := core.Resource{Source: "example", APIVersion: "v1", Kind: "Disk", Name: "disk", UID: "disk-id"}
	target := core.Resource{Source: "example", APIVersion: "v1", Kind: "Machine", Name: "host", UID: "host-id"}
	event := Observation{ResourceMetadata: ResourceMetadata{Resource: resource}, Relationships: []Relationship{{Target: target, Match: MatchByUID}}}
	if err := ledger.Observe(ResourceAdded, event, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, ok := ledger.GetByID(resource.Source, resource.UID)
	if !ok || record.Resource().Source != "example" || record.Resource().UID != resource.UID || len(record.Relationships) != 1 || record.Relationships[0].Target != target {
		t.Fatalf("unexpected record: %+v", record)
	}
	if err := ledger.ObserveMissingResource(resource.Source, resource.UID, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, _ = ledger.GetByID(resource.Source, resource.UID)
	if !record.Deleted {
		t.Fatal("resource was not marked deleted")
	}
}

type externalLedgerResource struct{ resource core.Resource }

func (r externalLedgerResource) LedgerData() Observation {
	return Observation{ResourceMetadata: ResourceMetadata{Resource: r.resource}}
}

func TestLedgerAcceptsResourceImplementationsAndSeparatesSources(t *testing.T) {
	l := New("run")
	for _, source := range []string{"kubernetes", "external"} {
		obj := externalLedgerResource{resource: core.Resource{Source: source, APIVersion: "v1", Kind: "Disk", Name: "disk", UID: "same-id"}}
		if err := l.Observe(ResourceAdded, obj, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := l.GetByID("", "same-id"); ok {
		t.Fatal("lookup without a source matched a resource from another source")
	}
	if err := l.ObserveMissingResource("external", "same-id", time.Now()); err != nil {
		t.Fatal(err)
	}
	first, ok := l.GetByID("external", "same-id")
	if !ok || !first.Deleted {
		t.Fatalf("external record %+v", first)
	}
	second, ok := l.GetByID("kubernetes", "same-id")
	if !ok || second.Deleted {
		t.Fatalf("kubernetes record %+v", second)
	}
}

func TestLedgerStoresOnlySuppliedRelationships(t *testing.T) {
	ledger := New("attempt")
	obj := observation("uid", "claim")
	obj.Relationships = []Relationship{{Target: core.Resource{Kind: "PersistentVolume", Name: "disk", UID: "pv"}, Match: MatchByUID}}
	if err := ledger.Observe(ResourceAdded, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.Relationships = nil
	if err := ledger.Observe(ResourceUpdated, obj, time.Now()); err != nil {
		t.Fatal(err)
	}
	if record, ok := ledger.GetByID(obj.Source, obj.UID); !ok || len(record.Relationships) != 0 {
		t.Fatalf("ledger retained a relationship absent from the update: %+v", record)
	}
}
