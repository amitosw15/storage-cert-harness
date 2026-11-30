package inventory

import (
	"context"
	"k8s.io/apimachinery/pkg/api/meta"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// WorkloadCollections enumerates the API collections used by the harness workloads.
func WorkloadCollections() []Collection {
	var out []Collection
	add := func(version string, kinds ...string) {
		for _, name := range kinds {
			kind := schema.FromAPIVersionAndKind(version, name)
			gvr, _ := meta.UnsafeGuessKindToResource(kind)
			out = append(out, Collection{Kind: kind, Resource: gvr.Resource})
		}
	}
	add("v1", "Namespace", "Pod", "PersistentVolumeClaim", "PersistentVolume", "ConfigMap", "Secret", "ServiceAccount")
	add("kubevirt.io/v1", "VirtualMachine", "VirtualMachineInstance", "VirtualMachineInstanceMigration")
	add("cdi.kubevirt.io/v1beta1", "DataVolume", "DataSource", "StorageProfile", "VolumeImportSource")
	add("storage.k8s.io/v1", "StorageClass", "VolumeAttachment")
	add("snapshot.kubevirt.io/v1beta1", "VirtualMachineSnapshot", "VirtualMachineSnapshotContent")
	add("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "VolumeSnapshotContent")
	add("apps/v1", "ControllerRevision")
	add("policy/v1", "PodDisruptionBudget")
	add("rbac.authorization.k8s.io/v1", "RoleBinding")
	return out
}

// FirstExecution returns the execution whose baseline was captured at startup.
func (o *Observer) FirstExecution() *ExecutionInventory { return o.first }

// Confirm checks a snapshot against fresh lists while the original watches stay open.
func (e *ExecutionInventory) Confirm(ctx context.Context) Snapshot {
	o := e.observer
	if o.tracker != nil {
		return o.tracker.refresh(ctx, true)
	}
	type result struct {
		items map[types.UID]Object
		gap   string
	}
	results := make([]result, len(o.collections))
	var wg sync.WaitGroup
	for i, c := range o.collections {
		wg.Go(func() {
			items, _, err := c.list(ctx)
			results[i].items = items
			if err != nil {
				results[i].gap = c.Kind.String() + ": " + err.Error()
			}
		})
	}
	wg.Wait()
	o.mu.Lock()
	defer o.mu.Unlock()
	l := *e.ledger
	l.objects = maps.Clone(e.ledger.objects)
	var gaps []string
	for _, res := range results {
		if res.gap != "" {
			gaps = append(gaps, res.gap)
			continue
		}
		for uid, obj := range res.items {
			if old, ok := l.objects[uid]; ok {
				if old.Deleted || old.ResourceVersion == obj.ResourceVersion {
					continue
				}
				obj.OwnerReferences = slices.Clip(obj.OwnerReferences)
				obj.relationships = slices.Clip(obj.relationships)
			}
			if err := l.Observe(watch.Modified, obj, time.Now()); err != nil {
				gaps = append(gaps, err.Error())
			}
		}
	}
	s := l.Snapshot()
	for r, reason := range o.unavailable {
		gaps = append(gaps, r+": "+reason)
	}
	s.Gaps = append(s.Gaps, gaps...)
	sort.Strings(s.Gaps)
	s.Gaps = slices.Compact(s.Gaps)
	return s
}

// WaitForDeletion keeps terminating UIDs in scope until the API reports deletion.
func (e *ExecutionInventory) WaitForDeletion(ctx context.Context) (Snapshot, error) {
	o := e.observer
	for {
		o.mu.Lock()
		if o.changed == nil {
			o.changed = make(chan struct{})
		}
		changed := o.changed
		o.mu.Unlock()
		s := e.Snapshot()
		if o.tracker != nil && ctx.Err() == nil {
			s = o.tracker.refresh(ctx, false)
		}
		if err := ctx.Err(); err != nil {
			return s, err
		}
		if len(s.Survivors) == 0 {
			s = e.Confirm(ctx)
			if err := ctx.Err(); err != nil {
				return s, err
			}
			if len(s.Survivors) == 0 {
				return s, nil
			}
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-o.ctx.Done():
			return s, o.ctx.Err()
		case <-changed:
		}
	}
}
