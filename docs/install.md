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
- [cert-manager](https://cert-manager.io) in the cluster. One `ClusterIssuer`,
  `comet-ca`, signs the webhook's serving certificate, the agent's client
  certificate for providers and each provider's serving certificate.
  Certificates for element access are not part of the bundle. The issuer is
  cluster-scoped so that the CA's private key lives in cert-manager's cluster
  resource namespace and not in `comet-system`, where the agent reads Secrets.
- A CNI that enforces `NetworkPolicy`. Without one the isolation below does
  not apply.
- Nodes that reach the management network, labeled
  `comet.datumapis.com/management-reach=true`. The agent runs only on them.
  This label name is the bundle's own choice; the design does not name one.

## Layout

| Directory | What it installs |
|---|---|
| `config/base` | The namespace, the CRDs, the controller and agent (2 replicas each, leader elected), a disruption budget for the controller, one service account per component bound to its generated role, the certificate issuers (cluster-scoped, with the CA in the `cert-manager` namespace), and the network policies |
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
| Monitoring namespace | `comet-metrics-ingress` NetworkPolicy | Required for metrics. The controller and the agent serve metrics on port 8080, and default deny blocks them. Add one `namespaceSelector` rule on `kubernetes.io/metadata.name` for the namespace your metrics collector runs in. With none, no series arrive, and an alert that reads a missing series as no data stays silent |
| cert-manager's cluster resource namespace | `metadata.namespace` of the `comet-ca` Certificate | `cert-manager` by default. The `ClusterIssuer` reads the CA Secret from this namespace, so it must match the namespace your cert-manager is configured with (`--cluster-resource-namespace`). Patch it in your overlay if it differs |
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

## What the installer needs the right to apply

Besides the objects in `comet-system`, the bundle creates cluster-scoped
objects and one object in another namespace. The identity that applies it, such
as a Flux Kustomization's service account, needs rights for:

- the CRDs, the two `ClusterRole`s and their bindings;
- the `ClusterIssuer`s `comet-selfsigned` and `comet-ca`;
- the `comet-ca` Certificate in cert-manager's cluster resource namespace;
- the `ValidatingWebhookConfiguration` `comet`, which is applied from its own
  directory and so may be applied by a second identity.

## What the agent can read

The agent's role reads every Secret in `comet-system`, because it reads the
element credentials and CA bundles there. That includes the webhook's serving
key (`webhook-server-cert`) and the agent's own client key
(`comet-agent-provider-client`). The CA's private key is not among them, so a
compromised agent cannot issue certificates. It could still present the
webhook's certificate or its own. Keep other Secrets out of `comet-system`.

## Certificate lifetimes

cert-manager signs every certificate from the CA in `comet-system`.

| Certificate | Lasts | Renews |
|---|---|---|
| CA (`comet-ca`, in `cert-manager`) | 10 years | 2 years before the end, with the same key |
| Webhook serving, agent client, each provider's serving | 90 days | 30 days before the end |

Each component picks up renewed files without a restart. The controller's
webhook server watches its certificate files. The agent reads its client
certificate and the provider CA again on every connection. A provider checks
its three files every `--reload-interval` (1 minute by default) and, when they
change and load together, serves the new certificate and trusts the new CA on
its next connection. If the files do not load together, as in the middle of a
renewal, it keeps serving the current ones and tries again.

A CA renewal keeps the key, so leaves signed earlier still verify.

**Replacing the CA key.** Do this before the key is lost or exposed, not on a
schedule:

1. Set `spec.privateKey.rotationPolicy: Always` on the `comet-ca` Certificate
   and renew it (`cmctl renew -n cert-manager comet-ca`).
2. Renew every leaf at once: `cmctl renew --all -n comet-system`, and
   the provider certificates the same way.
3. Wait one `--reload-interval`, then check that each `Platform` is `Ready`.

Between steps 1 and 2, certificates from the old key fail verification, so
the agent cannot reach providers. That stalls staging and activation only:
committed element config is unaffected. Do it in a quiet window and keep it
short. The API server's trust of the webhook follows the CA automatically,
because cert-manager injects it.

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
4. Delete what lives outside it: the `comet-ca` Certificate in the
   `cert-manager` namespace, its `comet-ca` Secret, and the `ClusterIssuer`s
   `comet-selfsigned` and `comet-ca`. Deleting the namespace does not remove
   them.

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
  --certificate-identity-regexp 'https://github.com/datum-cloud/comet/.github/workflows/release.yaml@.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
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
