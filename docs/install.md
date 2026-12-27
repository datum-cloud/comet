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
| `config/galactic` | Optional component, for a site cluster. The Galactic module: a Deployment of 2 replicas (leader elected), its service account bound to its generated role, and its writer identity on the controller. See "Optional components" |
| `config/fleet-sync` | Optional, for the central cluster only. The `comet-fleet-sync` namespace, and in it the Fleet sync's Deployment of 2 replicas (leader elected), its settings and credential mounts, and its network policy |
| `config/fleet-sync-site` | Optional component, for each site cluster the Fleet sync writes to. The sync's service account and its access to network elements, and its writer identity and the site on the controller |
| `config/monitoring/galactic`, `config/monitoring/fleet-sync` | Optional. A `PodMonitor` for each of the two workloads, and for the sync the stale-inventory alert |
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
accept.** Keep other Secrets out of `comet-system`. The central Fleet sync's
credentials belong in `comet-fleet-sync`, which the agent has no access to; see
"The Fleet sync" below.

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

The alert for stale inventory belongs to the Fleet sync's monitoring, in
`config/monitoring/fleet-sync`; see "Optional components".

To test a change to the rules, run `task test-rules`. It downloads the pinned
`promtool`, checks its checksum and runs `hack/rules/rules_test.yaml`.

## Optional components

The components below change nothing in the core. With none of them selected, the
bundle holds no workload for either, and the controller has no `comet-galactic`
or `fleet-sync` writer identity, so admission refuses those labels.
`config/galactic` and `config/fleet-sync-site` are Kustomize components: list
them under `components:` of the overlay that includes `config/base`, as
`config/examples/overlay` does for the core. `config/fleet-sync` and the two
monitoring directories are plain kustomizations that you apply as resources.

### The Galactic module

Needs Galactic's CRDs in the site cluster. List `../../galactic` under
`components:`. It adds:

- the `comet-galactic` Deployment, 2 replicas with `--leader-elect`, with
  probes and a `metrics` port (8080) like the controller;
- a service account bound to the role `config/rbac/galactic_role.yaml`
  generates, by a `ClusterRoleBinding` and a `RoleBinding` in
  `comet-system`. It has no access to Secrets;
- `--writer-identity=comet-galactic=system:serviceaccount:comet-system:comet-galactic`
  on the controller;
- the module's pods in the existing `comet-dns-egress`,
  `comet-apiserver-egress` and `comet-metrics-ingress` policies, so the API
  server address and the monitoring namespace you set for the core cover it.

Its image is `ghcr.io/datum-cloud/comet-galactic`; the release pins its tag.

### The Fleet sync

The sync runs once, in the central cluster, and writes to each site cluster
with a credential that site cluster issues. It has two parts.

**The central part**, `config/fleet-sync`, applied to the central cluster only.
It creates the namespace `comet-fleet-sync` and puts everything below in it. It
holds the Deployment `comet-inventory-fleet` (2 replicas, `--leader-elect`, probes), a service
account and a Role that allow only its leader election lease and events, the
ConfigMap `comet-inventory-fleet`, and a network policy. You supply:

| Value | Where | Notes |
|---|---|---|
| Fleet namespace | ConfigMap key `fleet-namespace` | The Fleet namespace that holds the inventory. Empty in the bundle, and the sync refuses to start while it is |
| Site clusters | ConfigMap key `clusters.yaml` | One entry per site cluster: `site`, `fleetSite` and `kubeconfig`, the path of that cluster's credential file. The sync refuses to start on an empty list, a repeated site and a missing file |
| Platform table | ConfigMap key `platforms.yaml` | Fleet `DeviceType` name to comet `Platform` name, under `platforms:` |
| Credentials | Secret `comet-inventory-fleet-credentials` in `comet-fleet-sync`, which you create | Mounted at `/etc/comet-inventory-fleet/credentials`. It holds `fleet.kubeconfig` for Fleet's API server and one kubeconfig for each site cluster, named by `clusters.yaml`, for example `/etc/comet-inventory-fleet/credentials/site-a.kubeconfig`. The bundle issues and delivers none; the pods wait until the Secret exists |
| Egress | `comet-inventory-fleet` NetworkPolicy | Only name resolution is open. Add one `ipBlock` rule with the port for the central cluster's API server, for Fleet's and for each site cluster's |
| Metrics | same policy | Add an ingress rule with a `namespaceSelector` for the monitoring namespace, on port 8080 |

Replace the ConfigMap's keys with a patch in your overlay. Run the sync once, in the central
cluster, because only that cluster reaches Fleet, and give it a read-only Fleet
credential: the sync only reads Fleet.

A cluster that is both the central cluster and a site can hold both parts. They
stay in separate namespaces, and each identity reads only its own:

| Namespace | Holds | Who can read its Secrets |
|---|---|---|
| `comet-system` | The controller, the agent, the providers, the element credentials and the sync's site part | The agent |
| `comet-fleet-sync` | The central part and `comet-inventory-fleet-credentials` | No comet role. The sync's pods mount the one Secret |

Three settings would join the two again, so use none of them:

- `namespace:` in an overlay that includes `config/fleet-sync`;
- `spec.targetNamespace` on the Flux Kustomization that applies it. It renames
  the namespace and moves every central object, whatever the manifests say. The
  same holds for the one that applies `config/monitoring/fleet-sync`;
- a binding of an agent's role in `comet-fleet-sync`.

`--installation-namespace` on the sync stays `comet-system`, because it names
the namespace of the network elements in each site cluster.

**The site part**, `config/fleet-sync-site`, a component for each site cluster.
It adds the service account `comet-inventory-fleet`, and a Role and RoleBinding
in `comet-system` that allow:

| Resource | Verbs |
|---|---|
| `networkelements` | `get`, `list`, `watch`, `create`, `update` |
| `networkelements/status` | `update` |

and nothing else: no Secrets, no deletes, no other kind. The sync has no
generated role, because its code carries no RBAC markers; this one is written by
hand from what `internal/inventoryfleet/sync.go` does, so change it together
with the sync. The component also sets, on the controller,
`--writer-identity=fleet-sync=system:serviceaccount:comet-system:comet-inventory-fleet`
and `--site=$(COMET_SITE)`, read from the same `comet-install` key `site` the
agent uses. With them, admission accepts the sync's writes only as that
identity and only for elements of this site.

To issue the credential, create a token for the service account in each site
cluster (`kubectl -n comet-system create token comet-inventory-fleet
--duration=...`), put it in a kubeconfig for that cluster, and add the file to
the credentials Secret in the central cluster. Do not use a token Secret: it
would have to be in the site's `comet-system`, where that site's agent can read
it. Renew the token before it expires; the sync reads its files at start, so
restart it afterwards. An API server may issue a shorter token than you ask for,
so check the expiry it returns. The sync asks each site cluster for one element
every `--fleet-probe-interval`, so an expired or revoked token raises
`CometInventoryStale` even while Fleet is idle, and the log names the site.

**Moving an installation from v0.2.0 or earlier.** Those releases put the central
part in `comet-system`. Sites keep the copies they have while the sync is
stopped.

1. In your overlay, change `comet-system` to `comet-fleet-sync` in every patch
   and generator for the central part, and in the scrape configuration and alerts
   if you keep your own. Remove `namespace:` from an overlay that includes the
   central part, and `spec.targetNamespace` from each Flux Kustomization that
   applies it or its monitoring. Leave the site part and
   `--installation-namespace` as they are.
2. Stop the old sync, so that two never run at once: suspend the Flux
   Kustomization that applies it, if there is one, then run
   `kubectl -n comet-system scale deployment/comet-inventory-fleet --replicas=0`.
3. Create the namespace `comet-fleet-sync` and, in it, the Secret
   `comet-inventory-fleet-credentials`. If an agent ran in the same cluster, its role
   covered the old Secret, so replace every credential in it. Issue a new Fleet
   credential and revoke the old one. In each site cluster, delete the service
   account `comet-inventory-fleet`, which ends every token issued for it, apply
   the site part again to recreate it, and create a new token.
4. Check where the new version will go before you apply it. Build your overlay,
   and look for a namespace that Flux would set. The first command reads the central
   objects only, so an overlay that also holds the site part passes. It must print
   only `comet-fleet-sync`, and the second must print nothing for the central part:

   ```sh
   kustomize build --load-restrictor LoadRestrictionsNone <central overlay> \
     | awk '
         function flush() {
           if (name == "comet-inventory-fleet-central" || (name == "comet-inventory-fleet" &&
               kind ~ /^(Deployment|ConfigMap|NetworkPolicy|PodMonitor|PrometheusRule)$/))
             print (space == "" ? "none" : space)
           kind = name = space = ""
         }
         /^---/ {flush()}
         /^[^ ]/ {section = $1}
         /^kind:/ {kind = $2}
         section == "metadata:" && /^  name:/ {name = $2}
         section == "metadata:" && /^  namespace:/ {space = $2}
         END {flush()}' | sort -u
   kubectl get kustomizations.kustomize.toolkit.fluxcd.io -A \
     -o custom-columns=NAME:.metadata.name,TARGET:.spec.targetNamespace --no-headers \
     | awk '$2 != "<none>"'
   ```

   Without Flux, skip the second.
5. Apply the new version, and resume the Flux Kustomization.
6. Delete what is left in `comet-system` of the central cluster. Flux prunes the
   objects it applied, but not the Secret. The first command stops the rest unless
   the new sync runs in `comet-fleet-sync`. If it fails, delete nothing and go back
   to step 1:

   ```sh
   kubectl -n comet-fleet-sync rollout status deployment/comet-inventory-fleet --timeout=5m &&
   kubectl -n comet-system delete --ignore-not-found \
     deployment/comet-inventory-fleet configmap/comet-inventory-fleet \
     networkpolicy/comet-inventory-fleet secret/comet-inventory-fleet-credentials \
     serviceaccount/comet-inventory-fleet-central \
     role/comet-inventory-fleet-central rolebinding/comet-inventory-fleet-central \
     lease/comet-inventory-fleet.comet.datumapis.com
   ```

   Keep the service account, Role and RoleBinding named `comet-inventory-fleet`:
   they are the site part.
7. If you applied `config/monitoring/fleet-sync`, check that its `PodMonitor` and
   `PrometheusRule`, both named `comet-inventory-fleet`, are in `comet-fleet-sync`,
   then delete the old ones from `comet-system`.
8. If a site cluster holds a token Secret for the service account
   `comet-inventory-fleet`, give the sync a token from `create token` and restart
   it, then delete the token Secret, which also revokes its token.

### Monitoring the optional components

Apply `config/monitoring/galactic` where the module runs and
`config/monitoring/fleet-sync` where the sync runs, in addition to or instead
of `config/monitoring`. Each holds a `PodMonitor` that selects its Deployment's
pods by label and scrapes the port named `metrics`. The collector must be
admitted by the policy of each workload, as for the core.

`config/monitoring/fleet-sync` also holds the `PrometheusRule`
`comet-inventory-fleet`:

| Alert | Fires when |
|---|---|
| `CometInventoryStale` | `comet_inventory_fleet_seconds_since_last_sync` has been over 300 seconds for 1 minute |
| `CometInventorySyncRestarting` | the sync's container restarted 3 times in 15 minutes |

**The threshold.** The sync resets that series after each pass that wrote
everything it needed to, and after each probe of Fleet (every 10 seconds by
default, `--fleet-probe-interval`) that finds Fleet and every site cluster
answering while the last pass succeeded. A healthy sync therefore reads under 15 seconds, and a scrape
adds at most 30. While Fleet does not answer, or a site cluster refuses a
write or the sync's credential, nothing resets it and it grows. 300 seconds is 5 minutes of that, and
leaves a failed pass its first retries. The alert waits one more minute (`for: 1m`), because a standby that becomes leader reads old until its first pass or probe, which takes seconds; the count starts when a replica starts, not when it takes the lease.
To change it, replace the `300` in the alert's expression with a patch in your
overlay, and the summary, which names the 5 minutes. Only the leading replica
exports the series, and a missing series fires nothing, as for the core's
alerts. Test the rules with `task test-rules`.

**A site that does not answer.** It does not stop the sync of the other sites.
Each pass waits up to 10 seconds for a site's cache to sync (`SiteCacheWait`),
then skips that site and names it in the error, so the series above keeps
growing and `CometInventoryStale` fires. The first pass after a start may name a
site whose cache is not ready yet; the next one runs once the cache has synced.

**Restarts.** A sync that keeps exiting resets that series each time, so
`CometInventoryStale` cannot fire for it. `CometInventorySyncRestarting` counts
the restarts of the `inventory-fleet` container instead. It reads
`kube_pod_container_status_restarts_total`, so it needs kube-state-metrics
scraped by the same Prometheus. Without it the alert never fires, because a
missing series fires nothing.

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

1. In the central cluster, if it runs the central Fleet sync, remove that first.
   Delete the Flux Kustomizations that apply `config/fleet-sync` and
   `config/monitoring/fleet-sync`, if there are any, so that nothing brings them
   back. Then run `kubectl delete namespace comet-fleet-sync`, which stops the sync
   and deletes its credentials, and wait for it to finish. Revoke the Fleet
   credential. In each site cluster that stays, take `config/fleet-sync-site` out
   of the overlay and delete the service account `comet-inventory-fleet`, which
   ends the sync's tokens. To remove one site and keep the sync, take the site out
   of `clusters.yaml` and out of the credentials Secret, and restart the sync.
2. Delete the webhook configuration (`config/webhook-install`).
3. Delete the controller, the agent and the providers.
4. Delete the namespace `comet-system`.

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
