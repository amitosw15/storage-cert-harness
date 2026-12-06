package inventory

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// WorkloadCollections enumerates the API collections used by the harness workloads.
func WorkloadCollections() []Collection {
	var out []Collection
	add := func(version string, namespaced bool, kinds ...string) {
		for _, name := range kinds {
			kind := schema.FromAPIVersionAndKind(version, name)
			gvr, _ := meta.UnsafeGuessKindToResource(kind)
			out = append(out, Collection{Kind: kind, Resource: gvr.Resource, Namespaced: namespaced})
		}
	}
	add("v1", false, "Namespace", "PersistentVolume")
	add("v1", true, "Pod", "PersistentVolumeClaim", "ConfigMap", "Secret", "ServiceAccount")
	add("kubevirt.io/v1", true, "VirtualMachine", "VirtualMachineInstance", "VirtualMachineInstanceMigration")
	add("cdi.kubevirt.io/v1beta1", true, "DataVolume", "DataSource", "VolumeImportSource")
	add("cdi.kubevirt.io/v1beta1", false, "StorageProfile")
	add("storage.k8s.io/v1", false, "StorageClass", "VolumeAttachment")
	add("snapshot.kubevirt.io/v1beta1", true, "VirtualMachineSnapshot", "VirtualMachineSnapshotContent")
	add("snapshot.storage.k8s.io/v1", true, "VolumeSnapshot")
	add("snapshot.storage.k8s.io/v1", false, "VolumeSnapshotContent")
	add("apps/v1", true, "ControllerRevision")
	add("policy/v1", true, "PodDisruptionBudget")
	add("rbac.authorization.k8s.io/v1", true, "RoleBinding")
	return out
}
