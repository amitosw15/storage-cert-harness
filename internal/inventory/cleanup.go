package inventory

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
