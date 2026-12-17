package inventory

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"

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

const kubernetesSource = "kubernetes"

var (
	podKind        = corev1.SchemeGroupVersion.WithKind("Pod")
	namespaceKind  = corev1.SchemeGroupVersion.WithKind("Namespace")
	claimKind      = corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim")
	volumeKind     = corev1.SchemeGroupVersion.WithKind("PersistentVolume")
	attachmentKind = storagev1.SchemeGroupVersion.WithKind("VolumeAttachment")
	snapshotKind   = snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshot")
	contentKind    = snapshotv1.SchemeGroupVersion.WithKind("VolumeSnapshotContent")
)

type KubernetesObject struct {
	Observation
	data runtime.Object
}

// KubernetesPayload contains an allowlisted subset of a native object.
type KubernetesPayload struct{ Object runtime.Object }

func (p KubernetesPayload) Clone() SourcePayload {
	if p.Object == nil {
		return nil
	}
	return KubernetesPayload{Object: p.Object.DeepCopyObject()}
}

func (o KubernetesObject) LedgerData() Observation {
	if o.data == nil {
		return o.Observation
	}
	return o.WithSourceData(KubernetesPayload{Object: o.data})
}

type Object = KubernetesObject

var _ LedgerObject = KubernetesObject{}

type apiObject interface {
	metav1.Object
	runtime.Object
}

func newSource(kind schema.GroupVersionKind) apiObject {
	switch kind {
	case snapshotKind:
		return new(snapshotv1.VolumeSnapshot)
	case claimKind:
		return new(corev1.PersistentVolumeClaim)
	case podKind:
		return new(corev1.Pod)
	case volumeKind:
		return new(corev1.PersistentVolume)
	case attachmentKind:
		return new(storagev1.VolumeAttachment)
	case contentKind:
		return new(snapshotv1.VolumeSnapshotContent)
	default:
		return new(metav1.PartialObjectMetadata)
	}
}

func observeObject(kind schema.GroupVersionKind, source runtime.Object, executionLabels ...string) (Object, error) {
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
	return fromTyped(kind, source, executionLabels...)
}

func fromTyped(kind schema.GroupVersionKind, source runtime.Object, executionLabels ...string) (Object, error) {
	metadata, err := meta.Accessor(source)
	if err != nil {
		return Object{}, err
	}
	if metadata.GetUID() == "" || metadata.GetName() == "" {
		return Object{}, fmt.Errorf("missing identity for %s", kind)
	}
	labels := metadata.GetLabels()
	obj := Object{Observation: Observation{
		ExecutionID:     labels[ExecutionLabel],
		SkipCleanupWait: labels[kube.SkipCleanupWaitLabel] == "true",
	}}
	if obj.SkipCleanupWait {
		obj.CleanupWaitReason = strings.TrimSpace(metadata.GetAnnotations()[kube.CleanupWaitReasonAnnotation])
		if obj.CleanupWaitReason == "" {
			obj.CleanupWaitReason = kube.SkipCleanupWaitLabel + "=true"
		}
	}
	if obj.ExecutionID == "" && kind == namespaceKind {
		for _, label := range executionLabels {
			if obj.ExecutionID = labels[label]; obj.ExecutionID != "" {
				break
			}
		}
	}
	obj.ResourceMetadata.Resource = core.Resource{Source: kubernetesSource, Name: metadata.GetName(), Namespace: metadata.GetNamespace(), UID: string(metadata.GetUID())}
	obj.ResourceVersion = metadata.GetResourceVersion()
	obj.Finalizers = append([]string(nil), metadata.GetFinalizers()...)
	if deleted := metadata.GetDeletionTimestamp(); deleted != nil {
		at := deleted.Time
		obj.DeletionTimestamp = &at
	}
	for _, owner := range metadata.GetOwnerReferences() {
		obj.OwnerReferences = append(obj.OwnerReferences, OwnerReference{APIVersion: owner.APIVersion, Kind: owner.Kind, Name: owner.Name, UID: string(owner.UID)})
	}

	obj.SetGroupVersionKind(kind)
	obj.data = selectedFields(source)
	expected := newSource(kind)
	if _, metadataOnly := expected.(*metav1.PartialObjectMetadata); !metadataOnly && reflect.TypeOf(source) != reflect.TypeOf(expected) {
		return Object{}, fmt.Errorf("unexpected Go type %T for %s", source, kind)
	}

	return obj, nil
}

// selectedFields retains only fields used by relationship rules and discovery.
func selectedFields(source runtime.Object) runtime.Object {
	switch obj := source.(type) {
	case *corev1.Pod:
		pod := &corev1.Pod{}
		pod.Namespace = obj.Namespace
		pod.Spec.NodeName = obj.Spec.NodeName
		for _, volume := range obj.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: volume.PersistentVolumeClaim.DeepCopy()}})
			}
		}
		return pod
	case *corev1.PersistentVolumeClaim:
		return &corev1.PersistentVolumeClaim{Spec: corev1.PersistentVolumeClaimSpec{VolumeName: obj.Spec.VolumeName}}
	case *corev1.PersistentVolume:
		pv := &corev1.PersistentVolume{}
		if obj.Spec.ClaimRef != nil {
			pv.Spec.ClaimRef = obj.Spec.ClaimRef.DeepCopy()
		}
		if csi := obj.Spec.CSI; csi != nil {
			pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: csi.Driver, VolumeHandle: csi.VolumeHandle}
		}
		return pv
	case *storagev1.VolumeAttachment:
		attachment := &storagev1.VolumeAttachment{}
		attachment.Spec.NodeName = obj.Spec.NodeName
		attachment.Spec.Attacher = obj.Spec.Attacher
		if obj.Spec.Source.PersistentVolumeName != nil {
			name := *obj.Spec.Source.PersistentVolumeName
			attachment.Spec.Source.PersistentVolumeName = &name
		}
		return attachment
	case *snapshotv1.VolumeSnapshot:
		snapshot := &snapshotv1.VolumeSnapshot{}
		if obj.Status != nil && obj.Status.BoundVolumeSnapshotContentName != nil {
			name := *obj.Status.BoundVolumeSnapshotContentName
			snapshot.Status = &snapshotv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: &name}
		}
		return snapshot
	case *snapshotv1.VolumeSnapshotContent:
		content := &snapshotv1.VolumeSnapshotContent{}
		content.Spec.VolumeSnapshotRef = *obj.Spec.VolumeSnapshotRef.DeepCopy()
		return content
	default:
		return nil
	}
}

func (m *ResourceMetadata) SetGroupVersionKind(k schema.GroupVersionKind) {
	m.APIVersion = k.GroupVersion().String()
	m.Kind = k.Kind
}
func (m ResourceMetadata) GroupVersionKind() schema.GroupVersionKind {
	return schema.FromAPIVersionAndKind(m.APIVersion, m.Kind)
}
