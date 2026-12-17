# 0023. In-memory object inventory per test execution

- **Status:** Proposed
- **Date:** 2026-11-29
- **Tracking:** ECOPROJECT-5642

## Context

Workloads create resources whose underlying objects may outlive their parents.
An end-of-test query can miss a deleted parent that connects a survivor to the
execution. Watch events for related resources can also arrive in any order.

## Decision

Keep one in-memory ledger per execution and cluster, keyed by source and UID.
The caller supplies observations, pre-execution baseline objects, and coverage
gaps. A deletion marks the UID as deleted while retaining its record and
relationships. Baseline UIDs remain distinguishable from objects observed
during the execution.

A source translator produces one observation with generic metadata and an
optional sanitized payload. The ledger stores both together. It copies incoming
payloads and returns a defensive copy on demand. It has no Kubernetes client
or relationship rules. A separate resolver preserves verified links and
attributes the inventory to the execution.

The coordinator batches changed identities and schedules discovery once per
second when changes are pending. Cleanup waits for that batch and the
resulting lookups. Each lookup or retry reads the latest
record via the attempt’s read-only ResourceReader. The Korrel8r adapter uses
recorded fields to follow a missing parent. Discovery keeps no second copy
of the execution’s objects. A missed intermediate object can still prevent
recovery.
A coordinator serializes events, discovery results, and inventory queries on a
bounded Go channel per attempt. The tracker and the discovery worker
perform network operations outside that loop. Shared setup provisions a
Korrel8r service for each live kubeconfig and removes it after tracking ends.

## Decision notes

An end-of-test list is simpler but can lose links through deleted parents.
The in-memory ledger preserves observed evidence and accepts data from a
kubeconfig-backed tracker or a future controller. Its memory use grows with
observed UIDs, and a process restart loses the records. Watch and lookup gaps
remain visible so callers can assess incomplete coverage.
