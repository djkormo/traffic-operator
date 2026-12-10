Look at https://djkormo.github.io/traffic-operator/

# traffic-operator

> **Latest release: Helm chart `0.6.0` (appVersion `0.0.6`) — [release notes](#helm-chart-releases)**

`traffic-operator` is a Kubernetes operator designed to validate network connectivity and policy enforcement within a Kubernetes cluster and towards external endpoints.

It continuously reconciles `TrafficCheck` custom resources by orchestrating ephemeral probe jobs and reporting target reachability directly in the resource status.

## Architecture & How It Works

```
                                  +---------------------+
                                  |    TrafficCheck     |
                                  |   Custom Resource   |
                                  +----------+----------+
                                             |
                                             v
+------------------------+        +----------+----------+
|  Kubernetes API Server | <----> |   traffic-operator  |
+------------------------+        |  Controller Manager |
                                  +----------+----------+
                                             |
                                    Creates ephemeral Job
                                             |
                                             v
                                  +----------+----------+
                                  |    Probe Job / Pod  |
                                  | (nicolaka/netshoot) |
                                  +----------+----------+
                                             |
                    +------------------------+------------------------+
                    |                                                 |
                    v                                                 v
        +-----------+-----------+                         +-----------+-----------+
        |  In-Cluster Service   |                         |   External Endpoint   |
        |  (TCP / HTTP / HTTPS) |                         |  (TCP / HTTP / HTTPS) |
        +-----------------------+                         +-----------------------+
```

1. **User creates a `TrafficCheck` CR** defining targets (internal Kubernetes services or external endpoints).
2. **`traffic-operator` reconciles the CR** and spins up a targeted probe Job using the default image from its ConfigMap (`nicolaka/netshoot:latest` by default), unless `spec.probeImage` overrides it.
3. **Probe executes checks**: Supports TCP port connectivity, UDP, HTTP, and HTTPS endpoints with status code assertion and TLS verification controls.
4. **Operator updates CR status**: Collects results (status codes and failure messages) and sets `Ready=True` when every target matches its expected access (`AllTargetsMatched`), or `Ready=False` when one or more expectations fail (`AccessExpectationFailed`).
5. **Job cleanup**: Ephemeral jobs and pods are automatically cleaned up via Kubernetes `ttlSecondsAfterFinished`.

---

## Installation via Helm

The recommended way to deploy `traffic-operator` is via the provided Helm chart at https://djkormo.github.io/traffic-operator/

### Install the Chart

```bash
helm install traffic-operator ./charts/traffic-operator \
  --namespace traffic-operator-system \
  --create-namespace
```

The chart stores probe-job settings in a dedicated ConfigMap. Configure the image with `probe.defaultImage`; configure probe container requests and limits with `probe.resources`, and safe UID/GID values with `probe.podSecurityContext`. Settings are read for each newly created probe Job, so ConfigMap changes need no operator restart; already-running Jobs are unaffected. Security invariants remain enforced: probes must run as non-root with RuntimeDefault seccomp, no privilege escalation, a read-only root filesystem, and all capabilities dropped. An individual `TrafficCheck` can still override the image with `spec.probeImage`.

### Verify Deployment

```bash
kubectl get pods -n traffic-operator-system
```

For full Helm chart configuration options, see the [Chart README](charts/traffic-operator/README.md).

### Helm Chart History

| Chart version | Application version | Release |
|---|---|---|
| 0.6.0 | 0.0.6 | Released 2026-12-10 |
| 0.5.0 | 0.0.5 | Released 2026-11-25 |
| 0.4.0 | 0.0.4 | [traffic-operator-0.4.0](https://github.com/djkormo/traffic-operator/tree/traffic-operator-0.4.0) |
| 0.3.0 | 0.0.3 | [traffic-operator-0.3.0](https://github.com/djkormo/traffic-operator/tree/traffic-operator-0.3.0) |
| 0.2.0 | 0.0.2 | [traffic-operator-0.2.0](https://github.com/djkormo/traffic-operator/tree/traffic-operator-0.2.0) |
| 0.1.0 | 0.0.1 | [traffic-operator-0.1.0](https://github.com/djkormo/traffic-operator/tree/traffic-operator-0.1.0) |

---

## Installation via Kustomize

Alternatively, deploy using Kustomize:

```bash
make deploy IMG=djkormo/traffic-operator:0.0.6
```

---

## Usage Example

Create a `TrafficCheck` custom resource:

```yaml
apiVersion: network.djkormo.github.io/v1alpha1
kind: TrafficCheck
metadata:
  name: connectivity-check
  namespace: default
spec:
  podLabels:
    app: probe-client
  probeImage: nicolaka/netshoot:latest
  ttlSecondsAfterFinished: 120
  targets:
    - name: external-api
      type: External
      protocol: HTTPS
      host: api.github.com
      port: 443
      access: true
      path: /
      expectedStatusCode: 200
      timeoutSeconds: 5
    - name: internal-kubernetes-api
      type: KubernetesService
      protocol: HTTPS
      host: kubernetes
      namespace: default
      port: 443
      access: true
      path: /livez
      insecureSkipVerify: true
      expectedStatusCode: 401
      timeoutSeconds: 3
```

Check results:

```bash
kubectl get trafficcheck connectivity-check
kubectl describe trafficcheck connectivity-check
```

Each `TrafficCheck` supports at most 100 targets, and probe logs are capped at 1 MiB. Probe Jobs and pods have a 10-minute active deadline; probe containers request 10m CPU and 32 MiB memory, with limits of 500m CPU and 128 MiB memory. Kubernetes Service targets resolve as `<service>.<namespace>.svc`, using the probe pod's DNS search domains instead of assuming `cluster.local`. Target names and target namespaces must be DNS labels. Hosts must be hostnames or IP addresses. HTTP paths must start with `/` and may contain only letters, digits, `.`, `_`, `~`, `/`, `%`, and `-`; invalid targets are rejected by the controller and are never passed to a probe Job.

While a probe Job is pending, reconciliation waits for owned Job events rather than polling at a fixed interval.

Set `access: false` on a target to assert that the probe cannot reach it. The `Ready` condition is true only when every configured target has exactly one valid result and its observed result matches the expected `access` value; `.status.results[].reachable` reports whether a connection was confirmed. A false `reachable` value alone does not prove that traffic was blocked: inspect `outcome`, which can be `allowed`, `blocked`, `error`, or `inconclusive`. DNS failures, missing probe tools, malformed or missing results, and failed Jobs are errors and never satisfy `access: false`. `kubectl get trafficcheck` shows every target whose check did not pass—including errors and inconclusive results—in the `NONCOMPLIANT` column; existing failed results are backfilled on the next reconciliation. Omitting `access` defaults to `true`.

UDP probes are reported as `inconclusive`: sending a UDP packet without an application response cannot prove whether a NetworkPolicy allowed or dropped it, so it cannot make a check ready. Previously stored UDP successes are downgraded to `inconclusive` on the next reconciliation. `access` is an expectation only: the operator creates probe Jobs and reports results, but does not create or enforce NetworkPolicies. Configure a policy separately so it selects the probe pod. The labels under `spec.podLabels` are applied to that pod and should match the policy's pod selector.

```yaml
spec:
  podLabels:
    app: frontend
  targets:
    - name: blocked-database
      type: KubernetesService
      protocol: TCP
      host: database
      namespace: production
      port: 5432
      access: false
```

The deny example is also available as [`config/samples/network_v1alpha1_trafficcheck_deny.yaml`](config/samples/network_v1alpha1_trafficcheck_deny.yaml). It assumes your cluster has a policy that blocks the selected probe pod from reaching the database.

Additional examples in [`config/samples/`](config/samples/) cover [HTTP and HTTPS status checks](config/samples/network_v1alpha1_trafficcheck_http.yaml), [mixed allowed and blocked expectations](config/samples/network_v1alpha1_trafficcheck_mixed_access.yaml), and [UDP's inconclusive outcome](config/samples/network_v1alpha1_trafficcheck_udp_inconclusive.yaml). Apply these manifests individually; the HTTP and mixed-access examples assume the referenced services and matching NetworkPolicies exist in your cluster.

---

## Stopping and Triggering Reconciliation

### Stopping Reconciliation on a TrafficCheck

To temporarily or permanently stop reconciliation on a `TrafficCheck` resource (preventing probe jobs from being created or re-run), annotate the resource with `network.djkormo.github.io/stop-reconcile: "true"`:

```bash
# Stop reconciliation
kubectl annotate trafficcheck connectivity-check network.djkormo.github.io/stop-reconcile="true" --overwrite

# Equivalent aliases also supported:
kubectl annotate trafficcheck connectivity-check network.djkormo.github.io/reconcile="disabled" --overwrite
kubectl annotate trafficcheck connectivity-check network.djkormo.github.io/paused="true" --overwrite
```

While reconciliation is stopped, the operator skips probe job creation and logs that reconciliation is paused.

### Reconciling TrafficCheck After Jobs are Completed and Deleted

When a probe Job finishes, its results are recorded in the `TrafficCheck.status`. Kubernetes cleans up the Job and its Pod after `ttlSecondsAfterFinished` has elapsed. The controller does not automatically recreate a Job for the same spec generation after the Job is deleted, either manually or by TTL cleanup.

To run another probe, use one of these methods:

1. **On-demand re-run**: Set the re-run annotation. If the current Job still exists, the controller deletes it and then creates a replacement Job for the current generation. Once the old Job is gone and the replacement is created, the annotation is retained and reset to `"false"`.
   ```bash
   kubectl annotate trafficcheck connectivity-check network.djkormo.github.io/re-run="true" --overwrite
   ```
2. **Change the spec**: Updating the `TrafficCheck` spec creates a probe for the new generation, provided reconciliation is not paused.

Deleting a Job manually only removes that Job; it does not request another probe. Removing a stop or pause annotation resumes reconciliation but does not by itself rerun a Job that was already deleted. To remove a probe Job manually:
   ```bash
  kubectl delete job traffic-probe-connectivity-check-g1 -n default
   ```

---

## Development & Helm Makefile Targets

| Target | Description |
|---|---|
| `make build` | Build the operator manager binary |
| `make manifests` | Generate CRD and RBAC manifests |
| `make helm-update-crds` | Regenerate and copy CRDs to `charts/traffic-operator/templates/` |
| `make helm-update-rbac` | Regenerate and update RBAC templates in `charts/traffic-operator/templates/` from `config/rbac/` |
| `make helm-update` | Regenerate and update both CRDs and RBAC in the Helm chart |
| `make helm-lint` | Lint the Helm chart |
| `make helm-template` | Render the Helm templates |
| `make helm-docs` | Regenerate Helm documentation using `helm-docs` |
| `make helm-package` | Package the Helm chart into `dist/` |

---

## Helm Chart Releases

### 0.6.0 (2026-12-10)

- **Operator appVersion**: `0.0.6`
- Added Helm settings for probe-job CPU and memory resources and pod/container security contexts, with validation that preserves required security controls.
- Added `TrafficCheck` outcome reporting (`allowed`, `blocked`, `error`, or `inconclusive`) and clarified non-compliant reporting for failed and inconclusive checks; UDP checks are inconclusive.
- Tightened CRD validation for target names, namespaces, hosts, and HTTP paths, and capped each `TrafficCheck` at 100 targets.
- Hardened probe result handling so malformed, missing, or oversized results cannot be reported as successful checks.
- **Upgrade note**: Review existing `TrafficCheck` resources for the new target validation rules before updating them.

### 0.5.0 (2026-11-25)

- **Operator appVersion**: `0.0.5`
- Added the `probe.defaultImage` value and a ConfigMap to configure the operator's default probe image.
- Added ConfigMap access permissions and automatic operator pod rollout when the ConfigMap changes.
- Moved the TrafficCheck CRD into Helm templates and added `crds.enabled` (default: `true`) so it is included in rendered manifests and managed during upgrades.
- Added the `CheckTime` kubectl printer column for the most recent probe result.
- **Upgrade note**: Existing releases may need to adopt the already-installed CRD. The templated CRD is Helm-managed; uninstalling the chart can delete the CRD and its `TrafficCheck` resources. Set `crds.enabled: false` when managing the CRD separately.

### 0.4.0 (2026-11-22)

- **Operator appVersion**: `0.0.4`
- Added the `access` target expectation, defaulting to `true`
- Added support for asserting that traffic is blocked (`access: false`)
- Added a deny-policy sample for blocked connectivity validation
- Download: [`traffic-operator-0.4.0.tgz`](https://github.com/djkormo/traffic-operator/releases/download/traffic-operator-0.4.0/traffic-operator-0.4.0.tgz)

### 0.3.0 (2026-11-22)

- **Operator appVersion**: `0.0.3`
- Added `jobGeneration` status tracking for probe reconciliation
- Added probe re-run and reconciliation lifecycle improvements
- Download: [`traffic-operator-0.3.0.tgz`](https://github.com/djkormo/traffic-operator/releases/download/traffic-operator-0.3.0/traffic-operator-0.3.0.tgz)
