# Resource tracker relationships

The tracker starts from a test execution’s labeled Namespace and follows references to related objects. Each row describes a discovery rule. The ledger uses namespace membership, ownership evidence, and verified bindings to decide which UIDs cleanup waits for. [Inventory design](../../decisions/0022-execution-object-inventory.md)

| From | Discover | How to follow or verify the relationship |
| --- | --- | --- |
| Test execution | Namespace (cluster-scoped) | Look up the workload namespace by name. Verify its execution label and record its UID so a recreated namespace has a separate identity. |
| Namespace | Namespaced objects | Watch the selected kinds in that namespace. This covers VMs, VMIs, DataVolumes, PVCs, Pods, and supporting objects such as Secrets and RoleBindings. A child’s owner references can identify its specific parent by UID. |
| Pod | PVCs and node | Each `spec.volumes[].persistentVolumeClaim.claimName` identifies a claim in the Pod’s namespace. Pair each claim with `spec.nodeName` once scheduled. Mounting a shared claim establishes use only. |
| PVC | PV (cluster-scoped) | Once `spec.volumeName` is set, GET that PV. Verify `spec.claimRef` matches the PVC’s namespace, name, and UID. |
| CSI PV + scheduled Pod using its claim | VolumeAttachment (cluster-scoped) | For each observed node, compute the standard CSI attachment name from the PV’s volume handle, driver, and node name. GET the candidate and verify its `spec.source.persistentVolumeName`, `spec.attacher`, and `spec.nodeName` before recording its UID. |
| Source PVC used by a snapshot clone | Temporary VolumeSnapshot | Virtbench preflight resolves the source PVC’s namespace. Watch snapshots there and identify the one created by this execution’s label and `spec.source.persistentVolumeClaimName`. |
| VolumeSnapshot | VolumeSnapshotContent (cluster-scoped) | GET `status.boundVolumeSnapshotContentName`. Verify the content’s `spec.volumeSnapshotRef` matches the snapshot’s namespace, name, and UID. |
| Temporary StorageClass created by the harness | CDI StorageProfile (both cluster-scoped) | The create response identifies the generated class. GET the same-named profile and verify its owner reference against the class UID. The backend’s pre-existing class stays outside cleanup. |

For a Pod with two disks, each claim has its own PVC → PV branch. Re-evaluate a branch when its claim binds or a consuming Pod gets scheduled, whichever arrives last. Keep previously observed nodes through migration and verified UIDs through parent deletion. A named lookup can miss an attachment that disappears before the lookup succeeds.

## Reconciliation and cleanup

The tracker’s per-kind spread rules read observed bindings and Pod placements. A bound claim or snapshot yields a named storage lookup. A Pod rule joins each mounted claim with its verified CSI PV and its scheduled node. The client-go workqueue coalesces named lookups. A binding or placement change wakes the tracker, and periodic reads discover late arrivals and deletions.

Before completing cleanup the tracker refreshes its scoped collections and drains the lookups again. A missing candidate satisfies its current check. A failed API read produces a coverage gap. By default the harness waits up to 30 minutes after teardown, writes the last known states and gaps to the execution’s finish inventory, and continues. Plans may override `cleanup.timeout`, `cleanup.on_timeout`, and `cleanup.on_gap`.
