# Installing comet

This guide installs comet's core in one cluster from the `comet-kustomize`
bundle. The bundle is an OCI artifact, published on each release tag at
`ghcr.io/datum-cloud/comet-kustomize`, with its image references set to that
tag. The [design](design.md#deployment) says what each part does.

The bundle installs the controller, the agent, their access rules, the
admission webhook, the network policies and a template for provider
Deployments. The optional components are the Galactic module, the Fleet sync
and the monitoring component, which `config/monitoring` holds.

## Prerequisites

- A cluster that can reach the site's element management network.
- [cert-manager](https://cert-manager.io) in the cluster. One `Issuer` in the
  `comet-system` namespace signs the webhook's serving certificate, the
  agent's client certificate for providers and each provider's serving
  certificate. Certificates for element access are not part of the bundle.
- A CNI that enforces `NetworkPolicy`. Without one the isolation below does
  not apply.
- Nodes that reach the management network, labeled
  `comet.datumapis.com/management-reach=true`. The agent runs only on them.
  This label name is the bundle's own choice; the design does not name one.

## Layout

| Directory | What it installs |
|---|---|
| `config/base` | The namespace, the CRDs, the controller and agent (2 replicas each, leader elected), a disruption budget for the controller, one service account per component bound to its generated role, the certificate issuer, and the network policies |
| `config/webhook-install` | The `ValidatingWebhookConfiguration` alone, with the serving certificate's CA injected |
| `config/monitoring` | Optional. The alert rules and the scrape configuration for the controller and the agent, as a `PrometheusRule` and two `PodMonitor`s. Apply it only on a cluster that runs the Prometheus operator; the core includes none of its kinds |
| `config/provider` | The template for one provider: a Deployment of 2 replicas, a Service, a serving certificate and a network policy |
| `config/examples/overlay` | An example overlay with a site, one management prefix and one provider |

## Values you set

Write an overlay that includes `config/base`, and apply `config/provider` once
for each provider, each with its own `PROVIDER_NAME`.
`config/examples/overlay` shows the core with one provider.

| Value | Where | Notes |
|---|---|---|
| Site name | `comet-install` ConfigMap, key `site` | Required. The agent's `--site` takes it. The base value `CHANGE-ME` is a placeholder |
| Management prefixes | `comet-agent-elements-egress` NetworkPolicy | The agent may reach elements only here. Add one `ipBlock` rule per prefix, on the gNMI port (9339 unless an element sets `gnmi.port`). With none, the agent has no egress to elements |
| API server address | `comet-apiserver-egress` NetworkPolicy | Required. The controller and the agent reach the API server only at the `ipBlock` you add here, with its port (6443 on most clusters, 443 on some managed ones). With none, neither can start. Find the address with `kubectl get endpoints kubernetes` |
| Monitoring namespace | `comet-metrics-ingress` NetworkPolicy | Required for metrics. The controller and the agent serve metrics on port 8080, and default deny blocks them. Add one `namespaceSelector` rule on `kubernetes.io/metadata.name` for the namespace your metrics collector runs in. With none, no series arrive, and an alert that reads a missing series as no data stays silent |
| Provider name | `PROVIDER_NAME` variable of the provider's Flux Kustomization (`postBuild.substitute`), or `envsubst` | The DNS label the agent connects to, so it must equal `spec.provider` of the `Platform`. It names the Service, the Deployment (`comet-provider-<name>`) and the certificate. Use one Kustomization over `config/provider` for each provider |
| Provider image | `images:` of the overlay | The template names `ghcr.io/datum-cloud/comet-provider-reference`. Replace it with the provider's image, pinned by digest |
| Deployment repo identity | `--writer-identity=deployment-repo=...` on `comet-controller` | The username your deployment tooling applies comet objects as. The base uses Flux's `kustomize-controller` service account |
| Installation namespace | `--installation-namespace` | `comet-system`. The roles, certificates and policies all name it, so change it only with a full overlay |

The controller's other writer identities, `comet-controller` and
`comet-agent`, are set to the service accounts the bundle creates. The writers
`fleet-sync` and `comet-galactic` are unset, so admission refuses their labels
until an optional component sets them.

Each provider's policy denies all egress and admits only the agent, on the
provider port 9443. The provider pod has no service account, role or API
token, and mounts only its own serving certificate.

### API server egress on Cilium

An `ipBlock` for the API server does not match on every CNI. Cilium by
default does not match an API server that runs on cluster nodes by address, so
the controller and the agent could not start. There, leave
`comet-apiserver-egress` empty and add a `CiliumNetworkPolicy` that selects
the same pods (label `app.kubernetes.io/part-of: comet`, component
`controller` or `agent`) with an egress rule of
`toEntities: [kube-apiserver]` and the API server port. Other CNIs have their
own equivalent; use the one your CNI documents for the API server.

## Building

The directories name files in their siblings, such as the generated roles and
webhook manifests, so build them as Flux does, with no load restriction. Flux
needs nothing more. By hand, use
`kustomize build --load-restrictor LoadRestrictionsNone <dir>` and pipe the
result to `kubectl apply -f -` or `kubectl delete -f -`. A plain
`kubectl apply -k` refuses these directories. The provider template and the
example overlay hold `${PROVIDER_NAME}`; set it with a Flux Kustomization's
`postBuild.substitute`, or run `envsubst` on the build output.

## What the agent can read

The agent's role reads every Secret in `comet-system`, because it reads the
element credentials and CA bundles there. That includes the CA's private key
(`comet-ca`), the webhook's serving key (`webhook-server-cert`) and the agent's
own client key (`comet-agent-provider-client`). **A compromised agent can
therefore read the CA key and issue certificates the providers and the webhook
accept.** Keep other Secrets out of `comet-system`.

The issuer is a namespaced `Issuer` on purpose. A `ClusterIssuer` would let
anyone who can create a Certificate in any namespace get a client certificate
the providers accept, and then mutual TLS no longer shows that the caller is
the agent. An installer who wants the CA key out of the agent's reach can
instead run a `ClusterIssuer` with the CA key in cert-manager's namespace and
restrict who may request certificates from it with cert-manager's
approver-policy. That replaces the bundle's issuer, so it needs its own
overlay and review.

## Certificate lifetimes

cert-manager signs every certificate from the CA in `comet-system`.

| Certificate | Lasts | Renews |
|---|---|---|
| CA (`comet-ca`) | 10 years | 2 years before the end, with the same key (`rotationPolicy: Never`) |
| Webhook serving, agent client, each provider's serving | 90 days | 30 days before the end |

Each component picks up renewed files without a restart. The controller's
webhook server watches its certificate files. The agent reads its client
certificate and the provider CA again on every connection. A provider checks
its three files every `--reload-interval` (1 minute by default) and, when they
change and load together, serves the new certificate and trusts the new CA on
its next connection. If the files do not load together, as in the middle of a
renewal, it keeps serving the current ones and tries again. When a provider
swaps, it gives open connections 3 seconds to finish and then closes them,
including one that never completes its TLS handshake.

A CA renewal keeps the key, so leaves signed earlier still verify. cert-manager
1.18 and later default to a new key on every renewal, so the bundle sets
`rotationPolicy: Never` on the CA. Do not remove it.

**Replacing the CA key.** Do this before the key is lost or exposed, not on a
schedule:

1. Set `spec.privateKey.rotationPolicy: Always` on the `comet-ca` Certificate
   and renew it (`cmctl renew -n comet-system comet-ca`).
2. Renew every leaf: the webhook and agent certificates and each provider's,
   for example `cmctl renew --all -n comet-system`. Do them close together.
3. Wait for the kubelet to update the mounted Secrets, which can take a minute
   or two, and then one `--reload-interval`. Check that each `Platform` is
   `Ready`.
4. Set `rotationPolicy` back to `Never`.

Calls between the agent and a provider fail from the moment the leaves are
renewed unevenly, that is, once one of the two has a certificate from the new
CA and the other does not (during step 2), until step 3 ends. Step 1 alone
breaks nothing, because the existing leaves keep verifying against the old CA
in their own Secrets. The outage stalls staging and activation only: committed
element config is unaffected. Do it in a quiet window. The API server's trust
of the webhook follows the CA automatically, because cert-manager injects it.

## Monitoring

`config/monitoring` is optional, because its kinds come from the Prometheus
operator, which not every cluster runs. The core installs and runs without it.
Apply it, through a Flux Kustomization of its own or by hand, once the operator's
CRDs exist. It holds:

- One `PodMonitor` for the controller and one for the agent. Each selects the
  pods of its Deployment by the `app.kubernetes.io` labels `config/base` sets and
  scrapes the container port named `metrics` (8080). The agent's monitor sets
  `honorLabels`, because the agent's series carry a `namespace` label of their own.
- One `PrometheusRule`, `comet`, with the alerts below.

The metrics collector must still be admitted by the `comet-metrics-ingress`
network policy (see "Values you set"), and your Prometheus must select these
objects. If it selects by label, add that label with a patch in your overlay.

Only the leading replica of the controller and of the agent exports the series. A
standby exports none, and the rules treat a missing series as no data: none fires on
it, and none reads it as 0. A firing alert is held for 5 minutes after its series
vanish (`keep_firing_for`), so a change of leader does not resolve it. This also
delays a real resolution by up to 5 minutes. The `keepFiringFor` field needs Prometheus
2.42 or later and an operator whose `PrometheusRule` has it; an older operator drops
it, and a firing alert then resolves when the series are missing.

| Alert | Fires when |
|---|---|
| `CometDeploymentDegraded` | Any `ConfigDeployment` has `Degraded` true |
| `CometDeploymentRecoveryConflict` | Any `ConfigDeployment` has `RecoveryConflict` true |
| `CometDeploymentDrifted` | Any `ConfigDeployment` has `Drifted` true. The series reads 0 until the agent reports drift |
| `CometElementNoVerifiedSession` | An element's gNMI session has not been `Verified` for 10 minutes |
| `CometAgentHeartbeatStale` | A deployment's heartbeat has been older than 60 seconds for 1 minute. The wait covers the 30 second heartbeat interval and the scrape lag |
| `CometReleaseFailedUnverified` | A release is `Failed` without `recoveryVerified` |
| `CometReleaseTargetStuck` | A release has `TargetStuck` true. The controller's `--stuck-target-after` already applies the delay |

**The heartbeat threshold.** A rule cannot read each `RolloutPolicy`'s
`heartbeatTimeoutSeconds`, so `CometAgentHeartbeatStale` uses that field's
default, 60 seconds, as a fixed threshold. If your policies set another timeout,
change the `60` in the alert's expression, in a patch in your overlay:

```yaml
patches:
- target:
    kind: PrometheusRule
    name: comet
  patch: |-
    - op: replace
      path: /spec/groups/1/rules/1/expr
      value: time() - max by (namespace, deployment) (comet_agent_heartbeat_timestamp_seconds) > 120
```

Also change the alert's summary, which names the threshold. The alert cannot see a
stopped agent: an agent that stops exports no heartbeat series. Watch the agent
Deployment's availability for that.

The alert for a stale `InventorySynced` belongs to the Fleet sync's optional
component, which is not part of this directory.

To test a change to the rules, run `task test-rules`. It downloads the pinned
`promtool`, checks its checksum and runs `hack/rules/rules_test.yaml`.

## Install

1. Install cert-manager and label the management nodes.
2. Apply your overlay without the webhook configuration, which is its own
   directory (see "Building" below).
3. Wait for a controller replica to be ready:
   `kubectl -n comet-system rollout status deployment/comet-controller`.
4. Apply the webhook configuration, `config/webhook-install`, through a second
   Flux Kustomization that depends on the first and waits for the controller's
   health, or by hand.

Install the webhook configuration only after step 3. Until a replica is ready
it refuses every write to a comet object, because every webhook fails closed.

## Uninstall

Remove things in this order:

1. Delete the webhook configuration (`config/webhook-install`).
2. Delete the controller, the agent and the providers.
3. Delete the namespace.

If the controller goes first, nothing is left to admit the deletion of comet
objects, and the namespace stays in `Terminating`. If that happens, delete the
`ValidatingWebhookConfiguration` named `comet`.

## Repairing an object with no writer label

An object without a `managed-by` label can exist only if someone created it
while the webhook configuration was not installed. Admission then refuses every
change to it. To repair one:

1. Delete the `ValidatingWebhookConfiguration` named `comet`.
2. Add the label with the right value, or delete the object.
3. Apply `config/webhook-install` again.

No writer rule applies while the configuration is absent, so keep that window
short.

## Verifying the bundle

Each release signs the bundle with cosign (keyless, by digest, for each tag it
is pushed under) and attaches build provenance to the release tag's digest, as
the images have. For example:

```sh
cosign verify ghcr.io/datum-cloud/comet-kustomize:<version> \
  --certificate-identity-regexp '^https://github\.com/datum-cloud/comet/\.github/workflows/release\.yaml@refs/tags/v' \
  --certificate-oidc-issuer-regexp '^https://token\.actions\.githubusercontent\.com$'
```

## While no controller replica runs

Every controller replica serves the webhooks, so the controller is in the path
of every write to a comet object. The bundle runs 2 replicas with a
disruption budget for that reason. If none is ready:

- Flux cannot apply intent, and the agent cannot write its journal or any
  status. The agent treats this like an API outage.
- An update that changes only labels or finalizers is refused too. An object
  with a finalizer that is already being deleted stays until a replica is back.
- Committed element config is unaffected.
- An admin who cannot bring a replica back can delete the webhook
  configuration, then install it again afterwards.

Right after a declaration changes, the intent webhook can for a moment decide
from the previous one, because it reads platforms from a cache. The object's
`Covered` condition then corrects itself.
