package inventory

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type trackedLookup struct {
	kind  schema.GroupVersionKind
	name  string
	token uint64
}

type observationSink interface {
	observe(watch.EventType, Object, bool, time.Time) error
	markGap(schema.GroupVersionKind, string)
	missing(corev1.ObjectReference, time.Time) error
	acceptLookup(trackedLookup, Object, bool, types.UID) (Object, bool, error)
	setLookupGaps([]string)
	requestExecution(schema.GroupVersionKind, string)
}
