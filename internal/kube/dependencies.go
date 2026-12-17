//go:build inventorydeps

package kube

// Pin the inventory and discovery dependencies so each PR can reproduce the offline build.
import (
	_ "github.com/google/uuid"
	_ "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	_ "k8s.io/api/core/v1"
	_ "k8s.io/api/storage/v1"
	_ "k8s.io/apimachinery/pkg/api/meta"
	_ "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	_ "k8s.io/apimachinery/pkg/watch"
	_ "k8s.io/client-go/dynamic"
	_ "k8s.io/client-go/tools/cache"
	_ "k8s.io/client-go/tools/clientcmd"
	_ "k8s.io/client-go/tools/pager"
	_ "k8s.io/client-go/tools/portforward"
	_ "k8s.io/client-go/tools/watch"
	_ "k8s.io/utils/ptr"
)
