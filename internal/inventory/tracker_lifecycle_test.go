package inventory

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/watch"
)

func TestTrackerPairedObjectLifecycle(t *testing.T) {
	api := NewTrackerTestAPI(t, fixtureKinds...)
	api.Publish(t, watch.Added, fixtureObject(namespaceKind, "preexisting"))
	observer := api.Start(t, "attempt-1")
	requireEmptyTrackerInventory(t, observer)
	type observation struct {
		version string
		deleted bool
	}
	want := map[string]observation{}
	w := newPairedWorkload()
	for _, obj := range w.foreign {
		api.Publish(t, watch.Added, obj)
	}
	for _, obj := range w.created {
		api.Publish(t, watch.Added, obj)
		want[string(obj.GetUID())] = observation{obj.GetResourceVersion(), false}
	}
	waitForSet := func(survivors []string) Snapshot {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		for {
			snap := observer.Snapshot()
			got := map[string]observation{}
			for _, r := range snap.History {
				got[string(r.UID)] = observation{r.ResourceVersion, r.Deleted}
			}
			if maps.Equal(got, want) && slices.Equal(uids(snap.Survivors), survivors) && len(snap.Gaps) == 0 {
				return snap
			}
			select {
			case <-ctx.Done():
				t.Fatalf("expected %d records and %d survivors; got %v, gaps %v", len(want), len(survivors), got, snap.Gaps)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	waitForSet(w.history)
	changed := fixtureObject(claimKind, "b")
	changed.SetFinalizers([]string{"example.test/hold"})
	api.Publish(t, watch.Modified, changed)
	want[string(changed.GetUID())] = observation{changed.GetResourceVersion(), false}
	waitForSet(w.history)
	time.Sleep(10 * time.Second)
	for _, obj := range w.deleted {
		api.Publish(t, watch.Deleted, obj)
		want[string(obj.GetUID())] = observation{obj.GetResourceVersion(), true}
	}
	snap := waitForSet(w.survivors)
	observer.Close()
	var out strings.Builder
	if err := snap.WriteReport(&out); err != nil {
		t.Fatal(err)
	}
	header, body, _ := strings.Cut(strings.TrimSpace(out.String()), "\n")
	gotRows := strings.Split(body, "\n")
	slices.Sort(gotRows)

	if header != "created=38 deleted=19 present=19 gaps=0" || !slices.Equal(gotRows, w.expectedRows) {
		t.Fatalf("finish report:\n%s", out.String())
	}
	t.Log(header)
}

func requireEmptyTrackerInventory(t *testing.T, o *Observer) {
	t.Helper()
	var out strings.Builder
	if err := o.Snapshot().WriteReport(&out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "created=0 deleted=0 present=0 gaps=0\n" {
		t.Fatalf("expected empty inventory, got %s", got)
	}
}

func TestTrackerEmptyExecution(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind)
	o := api.Start(t, "empty-run")
	requireEmptyTrackerInventory(t, o)
	o.Close()
	late := fixtureObject(namespaceKind, "late")
	late.SetLabels(map[string]string{ExecutionLabel: "empty-run"})
	api.Publish(t, watch.Added, late)
	requireEmptyTrackerInventory(t, o)
}
