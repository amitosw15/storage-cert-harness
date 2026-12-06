package inventory

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type TrackedLookup struct {
	Kind  schema.GroupVersionKind
	Name  string
	Token uint64
}

type EventSink interface {
	Observe(watch.EventType, Object, bool, time.Time) error
	MarkGap(schema.GroupVersionKind, string)
	Missing(corev1.ObjectReference, time.Time) error
	AcceptLookup(TrackedLookup, Object, bool, types.UID) (Object, bool, error)
	SetLookupGaps([]string)
}
