package kube

// SkipCleanupWaitLabel marks a resource that may remain after an execution.
const SkipCleanupWaitLabel = "storage-cert.openshift.io/skip-cleanup-wait"

// CleanupWaitReasonAnnotation describes why the resource is exempt from waiting.
const CleanupWaitReasonAnnotation = "storage-cert.openshift.io/cleanup-wait-reason"
