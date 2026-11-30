package inventory

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const ExecutionLabel = "storage-cert.openshift.io/execution-id"

const virtbenchRunLabel = "virtbench.portworx.com/run-id"
const kubeBurnerUUIDLabel = "kube-burner.io/uuid"

var (
	podKind        = corev1.SchemeGroupVersion.WithKind("Pod")
	namespaceKind  = corev1.SchemeGroupVersion.WithKind("Namespace")
	claimKind      = corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim")
	volumeKind     = corev1.SchemeGroupVersion.WithKind("PersistentVolume")
	attachmentKind = storagev1.SchemeGroupVersion.WithKind("VolumeAttachment")
	snapshotKind   = snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot")
	contentKind    = snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshotContent")
)

type matchMode uint8

const (
	matchByUID matchMode = iota
	matchByUniqueName
)

// A consumption link describes use of a target independently of execution ownership.
type relationship struct {
	target      corev1.ObjectReference
	match       matchMode
	consumption bool
}

type Object struct {
	metav1.PartialObjectMetadata
	ExecutionID          string
	boundVolume          string
	node, driver, handle string
	relationships        []relationship
}

type apiObject interface {
	metav1.Object
	runtime.Object
}

type relationshipRule struct {
	newObject func() apiObject
	apply     func(*Object, runtime.Object) error
}

func ruleFor[T apiObject](allocate func() T, extract func(*Object, T)) relationshipRule {
	return relationshipRule{
		newObject: func() apiObject { return allocate() },
		apply: func(obj *Object, source runtime.Object) error {
			typed, ok := source.(T)
			if !ok {
				return fmt.Errorf("unexpected Go type %T for %s", source, obj.GroupVersionKind())
			}
			extract(obj, typed)
			return nil
		},
	}
}

var relationshipRules = map[schema.GroupVersionKind]relationshipRule{
	snapshotKind: ruleFor(func() *snapshotv1.VolumeSnapshot { return new(snapshotv1.VolumeSnapshot) }, func(obj *Object, s *snapshotv1.VolumeSnapshot) {
		if s.Status != nil && s.Status.BoundVolumeSnapshotContentName != nil {
			obj.boundVolume = *s.Status.BoundVolumeSnapshotContentName
		}
	}),
	claimKind: ruleFor(func() *corev1.PersistentVolumeClaim { return new(corev1.PersistentVolumeClaim) }, func(obj *Object, claim *corev1.PersistentVolumeClaim) {
		obj.boundVolume = claim.Spec.VolumeName
	}),
	podKind:        ruleFor(func() *corev1.Pod { return new(corev1.Pod) }, addPodRelationships),
	volumeKind:     ruleFor(func() *corev1.PersistentVolume { return new(corev1.PersistentVolume) }, addVolumeRelationships),
	attachmentKind: ruleFor(func() *storagev1.VolumeAttachment { return new(storagev1.VolumeAttachment) }, addAttachmentRelationships),
	contentKind:    ruleFor(func() *snapshotv1.VolumeSnapshotContent { return new(snapshotv1.VolumeSnapshotContent) }, addContentRelationships),
}

func newSource(kind schema.GroupVersionKind) apiObject {
	if rule, ok := relationshipRules[kind]; ok {
		return rule.newObject()
	}
	return new(metav1.PartialObjectMetadata)
}

// Decode reads a serialized object from its collection.
func Decode(kind schema.GroupVersionKind, data []byte) (Object, error) {
	source := newSource(kind)
	if err := json.Unmarshal(data, source); err != nil {
		return Object{}, err
	}
	if got := source.GetObjectKind().GroupVersionKind(); got != kind {
		return Object{}, fmt.Errorf("expected %s, received %s", kind, got)
	}
	return fromTyped(kind, source)
}

// FromObject captures inventory from a typed or unstructured object using its collection kind.
func FromObject(kind schema.GroupVersionKind, source runtime.Object) (Object, error) {
	if _, err := conversion.EnforcePtr(source); err != nil {
		return Object{}, err
	}
	if kind.Version == "" || kind.Kind == "" {
		return Object{}, fmt.Errorf("incomplete collection kind %s", kind)
	}
	got := source.GetObjectKind().GroupVersionKind()
	dynamic, isDynamic := source.(runtime.Unstructured)
	if got != kind && (isDynamic || !got.Empty()) {
		return Object{}, fmt.Errorf("expected %s, received %s", kind, got)
	}
	if isDynamic {
		typed := newSource(kind)
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(dynamic.UnstructuredContent(), typed); err != nil {
			return Object{}, err
		}
		source = typed
	}
	return fromTyped(kind, source)
}

func fromTyped(kind schema.GroupVersionKind, source runtime.Object) (Object, error) {
	metadata, err := meta.Accessor(source)
	if err != nil {
		return Object{}, err
	}
	if metadata.GetUID() == "" || metadata.GetName() == "" {
		return Object{}, fmt.Errorf("missing identity for %s", kind)
	}
	obj := Object{ExecutionID: metadata.GetLabels()[ExecutionLabel]}
	if obj.ExecutionID == "" && kind == namespaceKind {
		obj.ExecutionID = cmp.Or(metadata.GetLabels()[virtbenchRunLabel], metadata.GetLabels()[kubeBurnerUUIDLabel])
	}
	partial := meta.AsPartialObjectMetadata(metadata)
	// Discard sensitive fields before copying metadata retained by the ledger.
	partial.Annotations = nil
	partial.ManagedFields = nil
	partial.Labels = nil
	partial.DeepCopyInto(&obj.PartialObjectMetadata)
	obj.SetGroupVersionKind(kind)
	if rule, ok := relationshipRules[kind]; ok {
		if err := rule.apply(&obj, source); err != nil {
			return Object{}, err
		}
	}
	return obj, nil
}

func addPodRelationships(obj *Object, pod *corev1.Pod) {
	obj.node = pod.Spec.NodeName
	for _, volume := range pod.Spec.Volumes {
		claim := volume.PersistentVolumeClaim
		if claim == nil || claim.ClaimName == "" {
			continue
		}
		ref := corev1.ObjectReference{Namespace: pod.Namespace, Name: claim.ClaimName}
		ref.SetGroupVersionKind(claimKind)
		obj.addRelationship(relationship{target: ref, match: matchByUniqueName, consumption: true})
	}
}

func addVolumeRelationships(obj *Object, pv *corev1.PersistentVolume) {
	if pv.Spec.CSI != nil {
		obj.driver = pv.Spec.CSI.Driver
		obj.handle = pv.Spec.CSI.VolumeHandle
	}
	obj.bindTo(claimKind, pv.Spec.ClaimRef, matchByUID)
}

func addAttachmentRelationships(obj *Object, attachment *storagev1.VolumeAttachment) {
	obj.node = attachment.Spec.NodeName
	obj.driver = attachment.Spec.Attacher
	if name := attachment.Spec.Source.PersistentVolumeName; name != nil {
		obj.bindTo(volumeKind, &corev1.ObjectReference{Name: *name}, matchByUniqueName)
	}
}

func addContentRelationships(obj *Object, content *snapshotv1.VolumeSnapshotContent) {
	obj.bindTo(snapshotKind, &content.Spec.VolumeSnapshotRef, matchByUID)
}

func (o *Object) bindTo(kind schema.GroupVersionKind, ref *corev1.ObjectReference, match matchMode) {
	if ref == nil || ref.Name == "" {
		return
	}
	target := *ref
	target.SetGroupVersionKind(kind)
	o.addRelationship(relationship{target: target, match: match})
}

func (o *Object) addRelationship(link relationship) {
	if !slices.Contains(o.relationships, link) {
		o.relationships = append(o.relationships, link)
	}
}
