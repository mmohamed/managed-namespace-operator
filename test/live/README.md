# Live test suite

**End-to-end** test suite that deploys the operator on a reachable Kubernetes
cluster (by default the current kubectl context, e.g. `docker-desktop`) and
verifies every behavior observable in production. Unlike the unit tests
(envtest), this suite validates the full chain: admission webhook (+ certificate
management), real RBAC, reconciliation, real HTTP callbacks, metrics and garbage
collection.

## Layout

```
test/live/
├── README.md                  ← this file
├── run-tests.sh               ← automated runner (49 assertions)
├── fixtures/                  ← test YAML (one file per scenario)
│   ├── callback-sink.yaml     ← test HTTP server (counter/flaky/timeout)
│   ├── metrics-reader-binding.yaml
│   ├── mn-basic.yaml
│   ├── mnc-basic.yaml         ← RoleBinding + ConfigMap (__TARGET__) + ClusterRole + callback
│   ├── mnc-invalid-yaml.yaml  ← rejected by the webhook
│   ├── mnc-invalid-pss.yaml   ← rejected by the webhook
│   ├── mnc-invalid-uri.yaml   ← rejected by the webhook
│   ├── mnc-pss-conflict.yaml  ← strictest-wins test
│   ├── mnc-propagation.yaml   ← MNC → existing MN propagation
│   ├── mnc-suspended.yaml     ← suspended configuration ignored
│   ├── mnc-ignore-on-error.yaml ← resource of an unknown kind ignored (ignoreOnError)
│   ├── mnc-callback-only-once.yaml
│   ├── mnc-callback-flaky.yaml
│   ├── mnc-callback-fail.yaml
│   ├── mnc-callback-timeout.yaml
│   ├── mnc-unmanaged.yaml + unmanaged-clusterrole.yaml
│   └── sink/                  ← test server source (main.go, Dockerfile)
```

## Prerequisites

1. A reachable cluster (`kubectl config current-context` — e.g. `docker-desktop`).
   > ⚠️ The suite creates/deletes **cluster-scoped** resources (ManagedNamespace,
   > ClusterRoleBindings…). Use a dedicated test cluster, not a production one.
2. The operator deployed:
   ```sh
   docker build -t medinvention/managed-namespace:dev .
   make deploy IMG=medinvention/managed-namespace:dev
   ```
3. cert-manager installed (**optional** — the operator works without it: when
   `--webhook-cert-path` is empty, it generates its own self-signed CA and
   injects the `caBundle` of its ValidatingWebhookConfiguration. The
   `config/default` (kustomize) scaffold requires it for the webhook
   certificate):
   ```sh
   kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.20.0/cert-manager.yaml
   kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=240s
   ```
4. Docker (to rebuild the `callback-sink` image; optional if the
   `mn-callback-sink:live` image already exists).

## Running

```sh
./test/live/run-tests.sh                      # current kubectl context
KUBE_CONTEXT=docker-desktop ./test/live/run-tests.sh
# or:
make test-live
```

The runner is **idempotent**: it cleans up residual state between phases
(`delete_all_mns`) and rebuilds the sink image if docker is available.
Non-zero exit code if a scenario fails; PASS/FAIL summary at the end of the run.

## Covered scenarios

| Phase | Verified scenarios |
|---|---|
| 1 | Callback server + curl client pod deployed |
| 2 | **Admission webhook**: rejects invalid YAML, invalid PSS level, non-HTTP URI scheme; accepts a valid configuration |
| 3 | **Lifecycle**: MN → Available ; Namespace created with propagated annotations/labels ; finalizer ; **PSS strictest-wins** ; managed RoleBinding/ClusterRole/ConfigMap ; `__TARGET__` substitution ; ownerReferences ; `suspended` configuration ignored ; namespace labeled `managednamespace.operator.medinvention.io/user-namespace=true` |
| 4 | **Propagation**: an MNC created *after* the MN propagates to existing namespaces (exercises the MNC→MN `Watches`) |
| 5 | **Callbacks**: `onlyOnChange` (1 call, stable after re-reconciliations) ; retries against a flaky endpoint ; failure → `Degraded` condition ; **recovery** → `Available` + `Degraded` removed ; client timeout honored |
| 6 | **Unmanaged resource**: a foreign ClusterRole (without management annotations) triggers `Degraded` instead of being adopted ; **shadowed namespace**: an MN whose name matches an existing unmanaged namespace surfaces `Degraded` (never silently ignored), the foreign namespace is **never deleted** when the shadowing MN is removed, and the MN recovers to `Available` once the foreign namespace is removed |
| 7 | **ignoreOnError**: a resource whose kind does not exist in the cluster is absorbed — MN stays `Available`, no `Degraded`, `resourcesReady` counts applied resources only, valid sibling resource applied, `Warning ResourceIgnored` event recorded in the operator namespace |
| 8 | **Deletion**: finalizer → Namespace deleted ; managed resources GC'd via ownerReferences |
| 9 | **Metrics**: `managednamespace_reconcile_total`, `managednamespace_callbacks_total` exposed (port-forward + SA token) |
| 10 | **Network isolation**: the `deny-user-namespace-ingress` NetworkPolicy is deployed with the expected allow-list semantics (`namespaceSelector` `DoesNotExist` on the `user-namespace` label) ; the webhook and health ports, and only those, are open to the API server and the kubelet ; namespaces created by the controller carry that label |

> **Note (phase 10)**: enforcement of NetworkPolicy depends on the CNI (Docker
> Desktop and kind before v0.24 do **not** enforce it), so this phase verifies
> the policy object structurally. On a cluster running an enforcing CNI (Calico,
> Cilium, recent kindnet, ...), pods in user namespaces are blocked from reaching
> the operator's metrics endpoint. The webhook and health ports stay open to any
> source unless `networkPolicy.controlPlaneCIDRs` is set.

## Behaviors observed during live tests (good to know)

1. **RBAC escalation prevention**: the manager service account cannot *create* a
   RoleBinding/ClusterRole granting permissions it does not hold itself.
   The fixtures therefore use roles the SA already holds
   (`managed-namespace-manager-role`, rules on `configmaps`). In production,
   see [docs/least-privilege-rbac.yaml](../../docs/least-privilege-rbac.yaml).
2. **Nondeterministic list order**: the informer cache does not guarantee the
   order of the MNC `List`. The operator now sorts by name
   (`slices.SortStableFunc`) for a deterministic application order.
3. **Exponential backoff**: a permanently failing callback causes exponential
   backoff (standard controller-runtime behavior). Removing the cause (the faulty
   MNC) restores reconciliation — phase 5c verifies this recovery.
4. **Callback semantics**: without `onlyOnChange`, a callback is executed on
   **every reconciliation** (including reconciliations triggered by events on
   the owned Namespace). This is the documented behavior; `onlyOnChange: true`
   only triggers the callback when the definition changes.

## Cleanup

```sh
kubectl delete mn --all 2>/dev/null
kubectl delete pod -n managed-namespace-system mn-sink-client --ignore-not-found
make undeploy                      # removes the operator
helm uninstall managed-namespace -n managed-namespace-system  # if deployed via helm chart
kubectl delete -f https://github.com/cert-manager/cert-manager/releases/download/v1.20.0/cert-manager.yaml  # if needed
```
