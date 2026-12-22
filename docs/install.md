# Installing comet

This guide installs comet's core in one cluster from the `comet-kustomize`
bundle. The bundle is an OCI artifact, published on each release tag at
`ghcr.io/datum-cloud/comet-kustomize`, with its image references set to that
tag. The [design](design.md#deployment) says what each part does.

The bundle installs the controller, the agent, their access rules, the
admission webhook, the network policies and a template for provider
Deployments. The optional components (the Galactic module and the Fleet sync)
and alert rules are not in it.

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
| `config/base` | The namespace, the CRDs, the controller and agent (2 replicas each, leader elected), a disruption budget for the controller, one service account per component bound to its generated role, the certificate issuers, and the network policies |
| `config/webhook-install` | The `ValidatingWebhookConfiguration` alone, with the serving certificate's CA injected |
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

## Building

The directories name files in their siblings, such as the generated roles and
webhook manifests, so build them as Flux does, with no load restriction. Flux
needs nothing more. By hand, use
`kustomize build --load-restrictor LoadRestrictionsNone <dir>` and pipe the
result to `kubectl apply -f -` or `kubectl delete -f -`. A plain
`kubectl apply -k` refuses these directories. The provider template and the
example overlay hold `${PROVIDER_NAME}`; set it with a Flux Kustomization's
`postBuild.substitute`, or run `envsubst` on the build output.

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
