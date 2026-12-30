# Managed Namespace Kubernetes Operator

## Description
A Kubernetes operator can be designed to enable cluster administrators to delegate namespace-level management to individual users while maintaining strict isolation across the cluster. This operator automates the creation and configuration of dedicated namespaces for each user, along with the appropriate Role-Based Access Control (RBAC) policies.

With this approach, users are granted full administrative control over their own namespace, allowing them to deploy, manage, and scale applications independently. At the same time, access to other namespaces in the cluster is strictly restricted, ensuring security and multi-tenancy.

The operator continuously enforces these access rules and can automatically reconcile any configuration drift, ensuring that permissions remain compliant with the intended policies. This provides a scalable and secure way to empower users without compromising the integrity of the overall cluster.

## Concept and configuration

### How it works
When a cluster administrator grants a user permission to manage `ManagedNamespace` resources, a `Namespace` with the same name is created for each `ManagedNamespace` created by the user, including a copy of all its annotations and labels. Additionally, the controller creates all resources defined through `ManagedNamespaceConfiguration` resources and executes all callbacks during every reconciliation process.
When newly created resources need to be linked to the target namespace, a `__TARGET__` slug can be used in resource content and callback URI / HTTP header values; it is then replaced with the target `ManagedNamespace` name.

```yaml
kind: ManagedNamespace
apiVersion: operator.medinvention.io/v1alpha1
metadata:
    name: myproject
    labels: 
      my-project-label: hot-project
    annotations:
      my-project-annotation: hot-project
```

### Configuration

A `ManagedNamespaceConfiguration` is a cluster-scoped resource that describes what should be
provisioned in **every** `ManagedNamespace`:

| Field | Description |
|---|---|
| `spec.suspended` | When `true`, the configuration is ignored by the controllers. The configuration controller also sets it to `true` automatically when the configuration is invalid (invalid YAML content, invalid PSS level, invalid callback URI or CA certificate). |
| `spec.pssconfiguration` | Pod Security Standards levels (`enforce`, `audit`, `warn` + versions) applied as labels on the managed namespaces. When several active configurations define the same category, **the strictest level wins** (`restricted` > `baseline` > `privileged`). |
| `spec.resources` | List of arbitrary Kubernetes resources to create/update in (or across) namespaces. Content is YAML; the name of each managed resource is suffixed with the target namespace name (`<name>-<namespace>`). Resources not carrying the operator management annotations are rejected to prevent adoption of foreign resources. |
| `spec.resources[].ignoreOnError` | When `true`, errors encountered while applying this resource (missing CRD, RBAC denial, conflict…) are logged and a `Warning` event (`ResourceIgnored`) is recorded in the operator namespace, but the reconciliation does not fail: the `ManagedNamespace` status stays `Available` and the resource is retried every minute (useful when the resource type is installed later on). Defaults to `false`: any apply error fails the reconciliation and marks the `ManagedNamespace` `Degraded`. |
| `spec.callbacks` | List of HTTP callbacks executed during reconciliation (see below). |

The configuration is validated twice with the same rules:
1. At admission time by a **validating webhook** (invalid objects are rejected with a clear field error).
2. At reconciliation time by the controller, which additionally auto-suspends invalid configurations instead of failing forever.

### Callback fields

Callbacks support timeouts, retries and change detection:

| Field | Default | Description |
|---|---|---|
| `uri` | – | Target URL. The `__TARGET__` slug is replaced with the namespace name. Scheme must be `http` or `https` (enforced by the webhook). |
| `method` | `GET` | HTTP method. |
| `successcodes` | 2xx | List of accepted response status codes. |
| `headers` | – | Static HTTP headers (`__TARGET__` supported in values). |
| `cacert` | – | Custom PEM certificate(s) used to verify the server TLS certificate. |
| `timeout` | `30s` | Maximum duration of a single request (Go duration string). |
| `retries` | `3` | Number of retry attempts on failure, with exponential backoff (1s, 2s, 4s, capped at 30s). |
| `onlyOnChange` | `false` | When `true`, the callback is executed only when its definition changed since the last successful execution (a fingerprint is recorded on the `ManagedNamespace`), instead of on every reconciliation. |

## Resources

Resources example : A new RoleBinding will be created within each new `ManagedNamespace`, and a copy of the ConfigMap (mn-configmap-xxx) will be created in the default namespace for each `ManagedNamespace`. This also works with cluster-wide resources.

```yaml
kind: ManagedNamespaceConfiguration
apiVersion: operator.medinvention.io/v1alpha1
metadata:
    name: main-config
spec:
    pssconfiguration: 
      audit: baseline 
      warnVersion: v1.36
    resources:
        - resource: 
            kind: RoleBinding
            apiVersion: rbac.authorization.k8s.io/v1
            name: admin-rolebiding
          content: |
            roleRef:
                kind: ClusterRole
                name: cluster-admin
                apiGroup: rbac.authorization.k8s.io
            subjects:
                - kind: Group
                  name: project-group
        - resource: 
            kind: ConfigMap
            apiVersion: v1
            name: mn-configmap
            namespace: default
          content: |
            metadata:
                annotations:
                    annotations/description: annotation-content
                labels:
                    labels/description: label-content
            data:
                dbname: dbname-__TARGET__
                path : "/"
```

Best-effort resources: when a resource depends on a type that may not exist yet
(e.g. a CRD installed later on), set `ignoreOnError: true` on that resource. The
apply error is then logged and a `Warning` event (`ResourceIgnored`) is recorded
in the operator namespace, but the `ManagedNamespace` status stays `Available`
and the resource is retried every minute:

```yaml
spec:
    resources:
        - resource:
            kind: Widget
            apiVersion: acme.example.com/v1
            name: mn-widget
          ignoreOnError: true
          content: |
            data:
                kind: widget-__TARGET__
```

## Callbacks
Callbacks example : For each reconciliation process of a `ManagedNamespace`, a callback will be executed.
See the [Callback fields](#callback-fields) table for `timeout`, `retries` and `onlyOnChange` options.

```yaml
kind: ManagedNamespaceConfiguration
apiVersion: operator.medinvention.io/v1alpha1
metadata:
    name: main-config
spec:
    callbacks:
        - uri: "https://www.google.com?target=__TARGET__"
          method: "GET"
          successcodes: [200, 201]
          timeout: "10s"
          retries: 3
          onlyOnChange: false
          headers:
            - name: CUSTOM_HTTP_HEADER
              value: custom-http-header-value
            - name: CUSTOM_HTTP_HEADER_WITH_TARGET
              value: custom-http-header-value-__TARGET__
          cacert: | 
            -----BEGIN CERTIFICATE-----
            xxxxxxxxxxxxxxxxxxxxxx
```

## Status, deletion and observability

### Status fields
Both CRDs expose:
- `status.conditions`: `Available=True` when the resource is reconciled
  successfully; `Degraded=True` when a reconciliation error occurred (Kubernetes
  convention: a problem-type condition is `True` when the problem is present).
  The stale `Degraded` condition is removed once the error is resolved.
- `status.lastSyncTime`
- `status.observedGeneration`

`ManagedNamespace` additionally exposes `status.resourcesReady`, the number of
resources successfully applied for that namespace.

### Deletion and finalizer
Each `ManagedNamespace` is protected by the finalizer
`managednamespace.operator.medinvention.io/finalizer`. When the CR is deleted,
the controller performs a best-effort deletion of the associated `Namespace`
and then removes the finalizer, so deletion never gets stuck. A namespace is
only deleted when it is **managed by that CR** (its `referred-to` annotation
matches the CR name): a namespace that merely shares its name with a
`ManagedNamespace` (shadowing) is never deleted. Managed resources are also
garbage collected through owner references.

> **WARNING**: uninstalling the operator while `ManagedNamespace` resources
> exist leaves their finalizer in place; remove the finalizer manually if the
> operator will not be reinstalled.

### Validation webhook
A validating webhook rejects invalid `ManagedNamespaceConfiguration` objects at
admission time (invalid YAML content, invalid PSS levels, invalid callback URI
scheme, invalid CA certificate...). It is enabled by default (`webhook.enable=true`
in the chart); set the `ENABLE_WEBHOOKS=false` environment variable on the manager
to disable it (also uninstall the webhook resources, otherwise admission requests
would fail against the absent webhook server).

The webhook server needs TLS certificates. Two modes are supported:

- **With cert-manager** (recommended for production/HA): set
  `certManager.enable=true` in the chart (or apply `config/certmanager` with
  kustomize). The serving certificate comes from a `Certificate` CR and
  cert-manager's cainjector fills the `caBundle`. Multiple manager replicas are
  safe in this mode.
- **Self-signed** (chart default, no cert-manager required): when no certificate
  path is provided (`--webhook-cert-path` empty), the manager generates its own
  ECDSA P-256 CA on first start, persists it in the
  `managed-namespace-webhook-ca` Secret (operator namespace), serves the webhook
  with a leaf signed by that CA, and a dedicated controller (`webhookcabundle`)
  keeps the `caBundle` of its `ValidatingWebhookConfiguration` in sync. The CA
  is stable across restarts: admission never observes a `caBundle` mismatch
  during an upgrade. Since every replica shares the same persisted CA, multiple
  replicas behave consistently in this mode as well.

  The self-signed CA is valid for **10 years and is not rotated automatically**.
  To rotate it (expiry, or suspected leak of the Secret), stop the manager,
  delete the Secret, then start the manager again: it generates a new CA and
  updates the `caBundle`. `ManagedNamespaceConfiguration` writes are rejected
  while the manager is stopped. Do not use a rolling restart: the old pod, still
  the leader, would put its previous CA back until the new one takes over.

  ```sh
  kubectl -n managed-namespace-system scale deployment managed-namespace-controller-manager --replicas=0
  kubectl -n managed-namespace-system wait --for=delete pod -l control-plane=controller-manager --timeout=60s
  kubectl -n managed-namespace-system delete secret managed-namespace-webhook-ca
  kubectl -n managed-namespace-system scale deployment managed-namespace-controller-manager --replicas=1
  ```

  Use cert-manager if you want managed certificates with automatic rotation.

### Metrics
The operator exports the following metrics on the controller-runtime metrics
endpoint (enabled via `--metrics-bind-address`):
- `managednamespace_reconcile_total{controller}`
- `managednamespace_reconcile_errors_total{controller}`
- `managednamespace_callbacks_total{controller}`
- `managednamespace_callbacks_errors_total{controller}`

### Network isolation
The Helm chart deploys (by default) a NetworkPolicy that protects the operator
from the user namespaces it manages: the ManagedNamespace controller labels
every namespace it creates with
`managednamespace.operator.medinvention.io/user-namespace=true`. The policy has
two ingress rules:

- **Rule A** allows ingress from any namespace that does **not** carry that
  label, while pods in user namespaces only get what rule B opens. Monitoring
  (Prometheus scraping the metrics port) and other system namespaces keep
  working.
- **Rule B** allows the webhook (`9443`) and health-probe (`8081`) ports. The
  API server (admission webhook calls) and the kubelet (liveness/readiness
  probes) reach the pod from the node host network or, on a managed control
  plane (GKE, EKS, AKS), from outside the cluster — such sources have **no
  namespace**, so a `namespaceSelector` can never match them. Scoping the
  allowance by port keeps it portable across clusters without hardcoding any
  control-plane or node CIDR. These two ports are not sensitive (admission
  validation over TLS, health checks); the metrics port (`8443`) is never opened
  by rule B and stays restricted to rule A plus its own authn/authz.

- Chart: `networkPolicy.enable` (default `true`); set
  `networkPolicy.controlPlaneCIDRs` to a list of CIDRs to restrict the webhook
  and health ports to your control-plane / node ranges instead of allowing them
  from any source (e.g. the GKE control plane CIDR). Kustomize:
  `config/default/networkpolicy.yaml` (included in `dist/install.yaml`).
- **Enforcement requires a CNI that implements NetworkPolicy** (Calico,
  Cilium, recent kindnet, ...). On a cluster whose CNI does not enforce it
  (e.g. Docker Desktop, or kind before v0.24), the policy is created but has no
  effect.
- Why no egress policy: NetworkPolicy is allow-list based. A policy denying
  egress to the operator namespace from user namespaces would have to allow
  *everything else*, including internet and API-server traffic — on an
  enforcing CNI that breaks user workloads. The ingress policy above already
  blocks user-namespace → operator traffic on every CNI that enforces
  NetworkPolicy at all. If source-side enforcement is wanted, apply an egress
  policy in the user namespaces yourself.

## Usage helm chart

```sh
helm upgrade --install managed-namespace dist/chart \
    --namespace managed-namespace-system \
    --create-namespace \
    --set manager.image.repository=medinvention/managed-namespace \
    --set manager.image.tag=dev \
    --wait \
    --timeout 5m 
```

> **NOTE**: If you encounter RBAC errors, you may need to grant the `managed-namespace-controller-manager` service account the necessary permissions to allow the controller to install all resources defined in `ManagedNamespaceConfiguration` resources.
> A baseline least-privilege ClusterRole is provided in [docs/least-privilege-rbac.yaml](docs/least-privilege-rbac.yaml); adapt it to the resource types used in your configurations. As a last resort:
```sh
cat <<EOF | kubectl apply -f -
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: managed-namespace-controller-manager-cluster-role-binding
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
- kind: ServiceAccount
  name: managed-namespace-controller-manager
  namespace: managed-namespace-system
EOF
```

## Usage from source

### Prerequisites
- go version v1.25+
- docker version 17.03+.
- kubectl version v1.11.3+.
- Access to a Kubernetes v1.11.3+ cluster.


### Deploy on the cluster 

```sh
# To Deploy on the cluster
make docker-buildx docker-push IMG=medinvention/managed-namespace:dev
# Install the CRDs into the cluster (make manifests for generation)
make install
# Deploy 
make deploy IMG=medinvention/managed-namespace:dev
# Apply sample
kubectl apply -k config/samples/
```

### Distribution

```sh
# Build the installer YAML File
make build-installer IMG=medinvention/managed-namespace:dev
# Apply manifest
kubectl apply -f https://raw.githubusercontent.com/mmohamed/managed-namespace/dev/dist/install.yaml
# Build Helm chart
kubebuilder edit --plugins=helm/v2-alpha # chart will be generated under 'dist/chart'
```

### Multi-architecture image

The manager image can be built for several CPU architectures in one command
and pushed to a registry as a manifest list:

```sh
make docker-buildx IMG=medinvention/managed-namespace:pr-8
```

The default platform list (see the `PLATFORMS` variable in the Makefile) is:
`linux/amd64`, `linux/arm/v7`, `linux/arm64`, `linux/ppc64le`, `linux/s390x`.
Override it if needed:

```sh
make docker-buildx PLATFORMS=linux/amd64,linux/arm64 IMG=myrepo/myimage:tag
```

Requirements: docker buildx with BuildKit enabled, and an authenticated access
to the target registry. The Go binary is cross-compiled natively (the builder
stage runs on the build platform and `GOARCH` is derived from `TARGETARCH`),
so no QEMU emulation is required. Verify the published platforms with:

```sh
docker buildx imagetools inspect medinvention/managed-namespace:pr-8
```

### Cleanup

```sh
# Delete the instances (CRs) from the cluster
kubectl delete -k config/samples/
# Delete the APIs(CRDs) from the cluster
make uninstall
# UnDeploy the controller from the cluster
make undeploy
```

**NOTE:** Run `make help` for more information on all potential `make` targets

### Live tests

An end-to-end test suite runs the operator against a real cluster (e.g. Docker
Desktop) and verifies every behavior live: webhook admission, namespace
lifecycle, resource application, PSS strictest-wins, callbacks (retries,
timeouts, only-once), propagation, finalizers and metrics.

```sh
make test-live   # or: ./test/live/run-tests.sh
```

See [test/live/README.md](test/live/README.md) for prerequisites and the
covered scenarios.

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.