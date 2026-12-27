# comet network element configuration

**Status: proposed.** None of this is implemented yet.

## Summary

Operators describe element configuration with typed, vendor-neutral Kubernetes resources. A controller resolves everything one element depends on into an immutable, digest-pinned `ConfigRevision`. A rollout manager promotes revisions under a release authorization, one failure domain at a time, by writing a single per-element activation point, the `ConfigDeployment`. A per-site agent, the only component holding element credentials, stages each candidate by diffing it against the element over gNMI, applies it with one transactional gNMI `Set`, watches health through gNMI `Subscribe`, and commits it after a stabilization window. If health fails, it restores the recovery revision the deployment names.

Three things sit outside comet's core, and the core depends on none of them:

| Concern | Component | How it connects | Ships from |
|---|---|---|---|
| Vendor support | Platform provider, one per vendor | A gRPC service of pure functions | A private repository |
| Inventory | `comet-inventory-fleet` | A controller that copies Fleet's network devices into `NetworkElement` objects | comet, optional |
| Galactic | `comet-galactic` | A controller that reads Galactic's topology and writes `BGPNeighbor` objects | comet, optional |

comet owns only the configuration subtrees a platform declares. Everything else belongs to the element's **baseline config**, which comet neither writes nor loads, management access in particular.

## Motivation

Today, a change to an element in service is a hand edit or a re-render of its whole baseline config. Nobody checks that both ends of a session agree, a change cannot be staged and rolled back by an API, and drift goes unseen.

Galactic already solved this for FRR on its nodes. Fabric-router gives reproducible revisions, release gating, per-failure-domain rollout, an activation journal and refusal by name of unmodeled config. Those semantics carry over to switches and routers. Building inside Galactic would tie element config to Galactic's releases, API and cell clusters, and leave sites without Galactic with nothing. So comet stands alone, and Galactic is integrated through an optional module.

The operator lives in the comet repository, alongside the existing command-line tool. comet is already the platform's tool for network elements, with a release pipeline and the right name. Little of its existing code is reused, since most of it is specific to SSH.

### Goals

- Typed intent for the constructs the underlay needs: interfaces, LAGs, VLANs and SVIs, and BGP (instance, neighbors, peer groups, policies, prefix sets, community sets, originated networks, static routes).
- Immutable revisions whose digests make an activation reproducible, and an import-to-compile parity test for every construct.
- Changes reach elements only under a release authorization, one element at a time within a failure domain, and a domain such as a ToR pair takes a change on all of its members or none.
- Each activation is one atomic gNMI `Set`. It is committed only after health holds through a stabilization window, and recovered to a named revision when health fails.
- Drift on owned paths is reported from gNMI `Subscribe` `ON_CHANGE` events, not from polling.
- comet's code, API, docs, tests and PRs name no vendor. Each vendor is supported through a private provider.
- Fleet is the inventory. comet keeps none of its own, and elements can be authored by hand where there is no Fleet, such as labs and tests.
- No dependency in either direction between comet's core and Galactic. Where both run, comet is the one place to see both ends of a fabric session.

### Non-goals

- Putting an element into service, upgrading its OS, and producing or loading its baseline config.
- Owning management access, AAA, the gNMI server, local users or syslog. These are never-owned paths (see [Ownership of element config](#ownership-of-element-config)).
- Allocating addresses or ASNs. Intent carries them, and an authoritative author is outside this design.
- A general CLI-text push. Config the typed API does not model is refused, not passed through.
- Tenant or overlay config on elements (EVPN VNIs per tenant). It could use the same pipeline, and is not designed here.
- Releases that span sites. One release authorization covers one installation, and coordinating a change across clusters is manual.
- BGP session authentication. Intent carries no secret material (see [Security](#security)).
- Elements that do not speak gNMI. A provider chooses what to send, but the agent only sends it over gNMI.

## Architecture

comet runs in each site cluster that can reach its elements' management network. A controller turns authored intent into revisions and rolls them out, and an agent applies each revision to its element over gNMI, using a private provider for the vendor translation.

![comet architecture](images/architecture.svg)

- **Galactic** has no arrow into comet's core. The optional `comet-galactic` workload reads its topology and writes switch-side `BGPNeighbor`s into the intent.
- **`comet-inventory-fleet`** sits outside the site cluster because it runs centrally and writes each site's `NetworkElement`s into it.
- **Not drawn:** the CLI and `comet-ssh`, which run on workstations, and the activation sequence, which is in the [Activation](#activation) diagram.

```mermaid
flowchart LR
  subgraph cluster["Site cluster"]
    intent["Typed intent<br/>Interface · VLAN<br/>BGPInstance · BGPNeighbor · …"]
    ne["NetworkElement"]
    ctrl["comet-controller<br/>resolver · rollout manager"]
    rev["ConfigRevision<br/>(immutable)"]
    dep["ConfigDeployment<br/>(one per element)"]
    auth["ReleaseAuthorization"]
    enr["Enrollment"]
    agent["comet-agent<br/>sole holder of element credentials"]
    prov["comet-provider-name<br/>private image · no egress · no Secrets"]
    inv["comet-inventory-fleet<br/>(optional)"]
    module["comet-galactic<br/>(optional)"]
    inv --> ne --> ctrl
    intent --> ctrl --> rev
    auth --> ctrl --> dep
    enr --> ctrl
    dep <--> agent
    rev --> agent
    agent -- "gRPC: compile · import · normalize" --> prov
    module -- "writes switch-side BGPNeighbors" --> intent
  end
  fleet["Fleet inventory"] -- "read only" --> inv
  fabric["Galactic FabricTopology<br/>(unchanged)"] -- "read only" --> module
  flux["Flux · per-cluster bundle"] --> intent
  flux --> auth
  flux --> enr
  agent == "gNMI over mTLS<br/>Get · Set · Subscribe" ==> dev["Site network elements"]
```

| Component | Role | Holds element credentials | Vendor knowledge |
|---|---|---|---|
| `comet-controller` | Resolves intent into revisions, resolves element bindings, runs the rollout manager | No | None |
| `comet-agent` | One active replica per cluster. Holds every element session for the site. Stages, applies, watches, commits and recovers | **Yes, the only one** | None: it calls providers |
| `comet-provider-<name>` | Translates typed config to and from one vendor's gNMI paths | No | All of it, privately |
| `comet-inventory-fleet` | Runs centrally. Copies Fleet's network devices into each site's `NetworkElement` objects | No | None in comet's code |
| `comet-galactic` | Writes the element side of Galactic fabric sessions | No | None |
| `comet` CLI | Imports, diffs and drift-checks an element from a workstation, with the agent's transport and providers. Exports the element list as an inventory file for `comet-ssh` | The operator's own | Through a local provider |
| `comet-ssh` | An extra, outside the core: runs commands and collects configs over SSH (see [The SSH tool](#the-ssh-tool)) | The operator's own SSH keys | Its own SSH platforms file |

Three terms are used precisely below. The controller **resolves** intent into a revision: it gathers and validates typed objects, and cannot produce gNMI. A provider **renders** a revision into gNMI updates. The agent **stages** a rendered revision (diffs it, applies nothing) and **activates** it (applies it).

Splitting controller and agent keeps the blast radius of a controller bug at "wrong revision proposed", which release gating and the agent's own checks catch. Only the agent can change an element, and it acts only on promoted, authorized, digest-matching revisions.

## API

Every kind is in `comet.datumapis.com/v1alpha1`. Kind names carry no prefix and use OpenConfig's vocabulary where OpenConfig has a term. Every CRD joins the `comet` category, so `kubectl get comet` lists all comet objects.

- **The group scopes the kinds,** so no kind carries a product prefix.
- **No kind name matches a Galactic kind.** `kubectl get` resolves a bare resource name to one group only, so a shared name would hide one of the two.
- **`v1alpha1` carries no compatibility promise.** Until `v1beta1`, a breaking API change ships with a migration note and no conversion webhook.

All kinds are namespaced. One installation uses one namespace, `comet-system`, and every reference between comet objects is a same-namespace name.

A **network element** is anything that forwards traffic and speaks gNMI with a provider behind it: a physical switch or router, a virtual network OS in a VM or container, or a cloud router appliance. The API makes no distinction. The term is the ITU and 3GPP one for any physical or virtual node that forwards traffic, chosen over "device", which reads as hardware only. Galactic nodes are not network elements, since fabric-router manages them.

| Kind | Short name | OpenConfig term | Group | Written by | Status written by |
|---|---|---|---|---|---|
| `NetworkElement` | `ne` | (a gNMI target) | Inventory | `fleet-sync`, or `deployment-repo` by hand | `comet-controller`, `comet-agent`, `fleet-sync` (own objects) |
| `NetworkElementBinding` | `nebind` | | Inventory | `deployment-repo` | `comet-controller` |
| `Platform` | `plat` | | Inventory | `deployment-repo` | `comet-controller`, `comet-agent` |
| `Interface` | `cif` | `interfaces` | Intent | `deployment-repo` | `comet-controller` |
| `VLAN` | `cvlan` | `vlans` | Intent | `deployment-repo` | `comet-controller` |
| `BGPInstance` | `bgpi` | `network-instance/protocols/bgp/global` | Intent | `deployment-repo` | `comet-controller` |
| `BGPNeighbor` | `bgpn` | `bgp/neighbors` | Intent | `deployment-repo`, `comet-galactic` | `comet-controller`, `comet-galactic` (own objects) |
| `BGPPeerGroup` | `bgppg` | `bgp/peer-groups` | Intent | `deployment-repo`, `comet-galactic` | `comet-controller` |
| `PolicyDefinition` | `poldef` | `routing-policy/policy-definitions` | Intent | `deployment-repo` | `comet-controller` |
| `PrefixSet` | `pfxset` | `defined-sets/prefix-sets` | Intent | `deployment-repo` | `comet-controller` |
| `CommunitySet` | `commset` | `bgp-defined-sets/community-sets` | Intent | `deployment-repo` | `comet-controller` |
| `BGPNetwork` | `bgpnet` | locally originated prefixes | Intent | `deployment-repo` | `comet-controller` |
| `StaticRoute` | `sroute` | `protocols/static-routes` | Intent | `deployment-repo` | `comet-controller` |
| `ConfigRevision` | `crev` | | Rollout | `comet-controller` | (no status) |
| `ConfigDeployment` | `cdep` | | Rollout | `comet-controller`, partly copied from the element's `Enrollment` | `comet-agent`, `comet-controller` (the drift restore record only) |
| `ActivationJournal` | `ajournal` | | Rollout | `comet-agent` | (no status) |
| `RolloutPolicy` | `rpol` | | Rollout | `deployment-repo` | (no status) |
| `ReleaseAuthorization` | `relauth` | | Rollout | `deployment-repo` | `comet-controller` |
| `Enrollment` | `enroll` | | Rollout | `deployment-repo` | `comet-controller` |
| `ConfigFragment` | `cfrag` | | Reserved (see [Intent](#intent)) | `deployment-repo` | |

There are 19 kinds and one reserved name. None of their names or short names is used by Galactic, network-services-operator or Fleet. `ConfigFragment` is reserved only: comet defines no CRD for it, and the name check keeps its kind and short name free.

**Writers.** Every object records its writer in `metadata.labels["comet.datumapis.com/managed-by"]`. The label protects an object only because admission ties each value to one identity:

- Each value maps to exactly one requesting identity: `deployment-repo` to the Flux ServiceAccount that applies the deployment repo, `fleet-sync` to the Fleet sync's credential, `comet-galactic` to that module's ServiceAccount, and `comet-controller` and `comet-agent` to their own.
- Admission refuses a create whose label does not match the requester, an update or delete from any other identity, and any change to the label itself.
- **Status is the exception.** A write to `status` comes from an identity the table names for status, which may differ from the label's owner. That identity cannot change the spec or the label. "Own objects" means that the writer may write status only on objects labeled as its own. A write to any other subresource is refused.
- **A `ConfigDeployment`'s status has two writers with their own fields.** `comet-controller` may change only `status.driftRestore`, its record of the drift restores it promoted (see [Drift](#drift)), and `comet-agent` may change every field but that one.
- An object with no label, which can exist only if it was created while the webhook was not installed, accepts no update or delete. An admin removes the webhook configuration to repair it (see [Admission](#admission)).
- Admission refuses a create, update or status write outside the installation namespace. An owner can still delete an object there.

So an authored object and one written by the Fleet sync or by `comet-galactic` never overwrite each other, and no writer can claim another's label.

### Network element

**`NetworkElement`** is comet's handle on one element. It is not an inventory record: its identity and placement come from Fleet, through the Fleet sync, or are authored by hand where there is no Fleet. The controller and agent never create it. Its name is at most 242 characters, because a `ConfigRevision` name adds a hyphen and ten hex digits to it and Kubernetes allows 253.

| Field | Set by | Meaning |
|---|---|---|
| `spec.fleetDeviceRef` | Fleet sync | The Fleet `Device` name and UID. Immutable, and absent on a hand-authored element |
| `spec.site` | Fleet sync | The agent reconciles only its own site's elements |
| `spec.serial` | Fleet sync | Identity. The agent refuses an element whose reported serial differs. A virtual element reports the serial or UUID its platform exposes |
| `spec.lifecycle` | Fleet sync | `Active`, `Decommissioning` or `Retired`, Fleet's own values |
| `spec.failureDomain` | Fleet sync, or a binding | The set of elements that back each other up, such as a ToR pair. A rack by default. Fleet has no pairing field, so a binding sets it where a rack is not the right set |
| `spec.platformRef` | Fleet sync | The `Platform` the sync derived from the element's Fleet device type. A value in `spec.reach.platformRef` or a binding wins over it |
| `spec.reach` | The author, on a hand-authored element | `role`, `platformRef`, `gnmi` (addresses, port, TLS server name, CA bundle ref) and `credentialsRef` |
| `status.resolved` | Controller | The effective `reach` values and failure domain, and where each came from: the spec, a named binding or a default |
| `status.currentRevisionRef` | Controller | The name and digest of the `ConfigRevision` the element's intent resolves to (see [Resolving intent](#resolving-intent)) |
| `status` | Controller | Conditions `Ready` and `IntentResolved` |
| `status` | Agent | Observed model, serial, OS version, gNMI capabilities, conditions `Reachable`, `IdentityVerified`, `OutOfBandManagement` (see [Ownership of element config](#ownership-of-element-config)) and `PlatformSupported` |
| `status` | Fleet sync | Condition `InventorySynced`, with the time of the last successful read, and `status.networkPorts`, the IDs of the Fleet device's `NetworkPort` components. The controller checks each Ethernet `Interface` of the element against them and sets the interface's `FleetPort` condition |

**`NetworkElementBinding`** supplies the `reach` fields Fleet does not hold. It shrinks to access settings and credentials as Fleet takes over the inventory facts (see [Inventory](#inventory)). It selects elements by name or by label and carries `role`, `platformRef`, `gnmi`, `credentialsRef` and, where the rack is not the right set, `failureDomain`. The controller resolves each element's effective values into `status.resolved`:

- A value in `spec.reach` wins over a binding.
- For `platformRef` the order is `spec.reach.platformRef`, then a binding, then `spec.platformRef`, which the Fleet sync derives. A field that came from `spec.platformRef` has the source `Inventory` in `status.resolved.sources`.
- For `failureDomain` a binding wins over `spec.failureDomain`, which holds the rack on an element from Fleet.
- Each field inside `gnmi` is resolved on its own, so one binding can supply the port and another the addresses.
- Two bindings that supply the same field for one element are a conflict, even with equal values: `Ready=False`, reason `BindingConflict`, and the field stays unset. The one exception is `failureDomain`: while two bindings conflict over it, the element keeps the failure domain it had resolved before, so an epoch in flight at the element still holds its domain. A field that `spec.reach` sets cannot conflict.
- `gnmi.port` defaults to 9339, and `gnmi.tlsServerName` is optional. Every other field is required, the failure domain included.
- An element with a required field unresolved is `Ready=False`, reason `FieldUnresolved`, with every missing field named. `status.resolved` still shows the fields that did resolve, but no revision is created or staged for the element.

**`Platform`** is the compile target for one network OS family and train. Its spec is immutable, so a change is a new object. The schema is vendor neutral: which vendor a platform is lives only in the private provider and in the `Platform` objects authored in the private deployment repo.

| Field | Meaning |
|---|---|
| `provider` | Name of the provider Service that serves this platform (see [Running providers](#running-providers)) |
| `providerPlatform` | The platform name in the provider's declaration, an opaque string. One provider can declare several platforms |
| `semanticsVersion` | The provider semantics version this platform pins. The agent refuses a provider that reports a different one |
| `parameters` | Provider-specific defaults (MTU, LACP rate, BFD profile), opaque to the core and validated by the provider at staging |
| `ownedPaths` | The paths this platform's revisions replace. A subset of what the provider declares it can own, or the platform is not ready |
| `neverOwnedPaths` | Paths the provider must not emit and the agent refuses to `Set`, whatever a provider returns. Admission refuses a `Platform` with an owned path that conflicts with one (see [Owned and never-owned paths](#owned-and-never-owned-paths)) |
| `status.declaration` | The provider's declaration of `providerPlatform`, published by the agent: coverage, ownable paths and change classes, and under `details` the rest, such as the OS trains and the health table, as canonical JSON of the contract's `Declaration` message |
| `status.conditions` | `Ready`, set by the controller from the declaration (see [Platform readiness](#platform-readiness)) |
| `commitConfirmed` | Whether this train honors the gNMI commit-confirmed extension. Default false, set only after a lab test proves it |

### Inventory

Fleet is the inventory. comet keeps none of its own.

`NetworkElement` objects reach a cluster in one of two ways:

- **The Fleet sync**, `comet-inventory-fleet`, copies Fleet's network `Device` records into `NetworkElement` objects. It is the production path, and the only package that imports Fleet's API. One instance runs centrally and delivers each site's elements to that site's cluster. Fleet's inventory is in the provider project's control plane and its viewer role has no per-site scope, so a sync at each site would put a project-wide credential at every site. A site keeps working from its local copies if the sync or the link to it is down.
- **By hand.** An operator authors `NetworkElement` objects in Git, including `spec.reach`. This is for labs, tests and any site Fleet does not cover.

comet's core does not read Fleet directly, for three reasons. Fleet does not hold what comet needs to reach an element, so comet needs its own object either way. The agent is at the site and Fleet is central, so the agent needs a local copy to keep working through a partition. And labs and CI have no Fleet.

A `NetworkElement` is a local projection, not a second source of truth. Its identity, placement and lifecycle fields mirror Fleet's with no translation layer.

**Facts come from Fleet, and access settings stay in comet.** Role, management address, intended OS version and redundancy pairing are facts about the element rather than about comet, so their home is Fleet. Fleet does not hold them yet, so a `NetworkElementBinding` supplies them until it does, and the Fleet sync takes over field by field. The gNMI port, TLS settings and the credentials reference stay in the binding for good: they are comet's own access configuration, and the Secrets they name live in the site cluster.

**The Fleet sync.**

Fleet's inventory is 11 namespaced kinds in `fleet.datumapis.com`, served by Milo in the provider project's control plane. Fleet states that it never configures a switch and that networking owns switch configuration, which is the role comet takes.

| comet field | Fleet source |
|---|---|
| Which records | A `Device` whose effective function is `network`: its own `spec.function`, or its `DeviceType`'s `class` when unset. A field selector on `spec.function` alone misses the inherited case |
| `fleetDeviceRef` | The `Device` name and UID. Nothing is derived from the name, since Fleet proposes opaque 10-character names |
| `serial` | `Device.spec.identity.serial`. A `Device` with `identity.unidentified: true` has none, and comet lists it `Ready=False` and never manages it |
| `site`, `failureDomain` | The `DeviceClaim`'s `spec.placement` and its `Rack` and `Facility`. That is the planned placement Fleet routes by. `Device.reportedPlacement` is not authoritative |
| `lifecycle` | `Device.spec.lifecycle`. `Retired` is terminal, and a hardware swap is a new `Device`, so a new `NetworkElement` |
| `platformRef` | `Device.spec.deviceTypeRef`, mapped through a private lookup table in the deployment repo |
| `role`, `gnmi`, `credentialsRef` | **Not in Fleet today.** Supplied by a `NetworkElementBinding`. Role and the management address move to Fleet once it models them. The gNMI port, TLS settings and `credentialsRef` stay in the binding |

**What Fleet does not hold.** A management address or hostname, the network OS or its version, a role (ToR, spine, border), a gNMI or SSH endpoint, a credential reference, a failure domain, or a ToR pairing. The only endpoint on a `Device` is its BMC's.

Until Fleet holds them, comet gets each one from here:

| Fact | Where comet gets it |
|---|---|
| Management address, gNMI port and TLS settings | A `NetworkElementBinding`, authored in the deployment repo and delivered by Flux |
| Role | A `NetworkElementBinding` |
| Credentials | A Secret in the site cluster, from the cluster's secret delivery. The binding holds only the reference |
| Platform | Derived from Fleet's device type through the deployment repo's private lookup table. A binding can set it directly |
| OS and version | Read from the element by the agent over gNMI, and checked against what the `Platform` supports. Nothing stores an intended version for comet |
| Failure domain and ToR pairing | The rack from Fleet's placement by default. A binding overrides it where the rack is not the right set |
| SSH endpoint | The same management address. `comet element export` writes it into the inventory file `comet-ssh` reads (see [The SSH tool](#the-ssh-tool)) |

On a hand-authored element, the author writes the same values in `spec.reach`.

**The reserved slot.** Fleet's proposal sketches a `NetworkDevice` kind in `networking.datumapis.com`, not implemented anywhere, that "owns switch-management configuration": a `deviceRef` and a `management` block with a gNMI endpoint, a credentials Secret ref and a trust Secret ref. comet's `NetworkElement` and `NetworkElementBinding` hold exactly those facts, so comet fills that slot. comet keeps its own kind name and API group, for the reasons given under [API](#api).

**What Fleet adds beyond identity.**

- **Ports.** A switch's ports are `Device.components` of type `NetworkPort`, from its `DeviceType`'s templates. The sync can check that every `Interface` names a port the element has.
- **Cabling.** A `Cable` joins two device components, so a server NIC can be traced to a switch port. Fleet already does this for network-services-operator, and requires the switch and port names in its cable records to match the network owner's. comet's `Interface.name` must therefore equal the Fleet component ID for that port.

The device-type-to-platform table keeps vendors private: Fleet's `DeviceType` names a model, and the sync's code treats both sides of the table as opaque strings.

If Fleet or the proposed `NetworkDevice` comes to hold them, bindings shrink to credentials.

**Lifecycle.**

- A new Fleet record creates a `NetworkElement` with no `ConfigDeployment`. Nothing is pushed until the element is enrolled.
- `Decommissioning` or `Retired` stops new activations. comet never removes config from an element because its record changed.
- A record that disappears marks the element `InventorySynced=False`. The object and its revisions stay until an operator removes them.
- A device deleted and created again under the same name has a new UID. The sync does not adopt the old element for it: the element gets `InventorySynced=False` with reason `DeviceReplaced`, and the new device is counted as an `ElementConflict` mapping failure. To resolve it, an operator deletes the old element once nothing needs it; the next pass creates an element for the new device. The old element's enrollment, config deployment and revisions are not carried over.
- If Fleet is unreachable, the last projection stands and activations continue. `InventorySynced` goes stale and alerts after a threshold.

### Intent

These kinds are vendor neutral and shaped after OpenConfig, so most of each provider is a mapping rather than a template. Every kind names its element with `networkElementRef`.

- **`Interface`**: `name`, `type` (`Ethernet`, `Aggregate`, `Loopback`, `Subinterface`), `adminState`, `description`, `mtu`, `addresses` (IPv4 and IPv6, including link-local only), `aggregate` (members, LACP mode and rate, min-links), `switchport` (access and trunk VLANs).
- **`VLAN`**: `vlanID`, `name`, an optional SVI interface ref.
- **`BGPInstance`**: one per element and network instance (only `default` is modeled). Local ASN, router ID, address families, multipath.
- **`BGPNeighbor`**, **`BGPPeerGroup`**: peer address and ASN, transport timers, BFD, address families and per-family policy.
- **`PolicyDefinition`**, **`PrefixSet`**, **`CommunitySet`**, **`BGPNetwork`**, **`StaticRoute`**.

Where a field means the same as in Galactic's BGP kinds (peer ASN, transport timers, BFD, extended next hop, family settings, policy terms), its name and shape match, so `comet-galactic` copies those fields unchanged. Nothing is imported from Galactic.

A field a platform's provider does not cover is refused by name, in the form `<field>: not covered by <platform>`. Admission refuses it when the object is written, from the coverage the provider declared, and the provider refuses it again at staging. It is never dropped silently.

**Typed config only.** A revision contains only typed resources, and config the typed API does not model is refused by name. Free-form config lives only outside owned paths, in the baseline. If a way out is ever needed, it is a `ConfigFragment` kind, which this design reserves but does not specify: native-model JSON (not CLI text), limited to prefixes a platform marks free-form-allowed, included in revisions and digests, always classed `Disruptive`, and deleted once a typed construct covers it.

### Revision and rollout

These follow the fabric kinds field for field wherever the semantics match.

| Kind | Modeled on | Differences |
|---|---|---|
| `ConfigRevision` | `FabricRouterRevision` | The target is a `NetworkElement` (name, UID, serial). `configuration` holds the resolved typed specs of every intent object for the element, which contain no secret fields. It has no rendered digest, because the controller cannot render |
| `ConfigDeployment` | `FabricRouterDeployment` | `source` is `Baseline`, `Shadow` or `Managed`. No `fence`, since an element does not move. Adds `activation.requiredInterfaces` next to `requiredPeers`, and `paused`, which replaces `suspended`. `source`, `sourceHandoff`, `paused` and `rebind` are copied from the element's `Enrollment`. Adds `releaseSequence`, the highest sequence promoted there (see [Running a release](#running-a-release)) |
| `RolloutPolicy` | `FabricRolloutPolicy` | Adds `driftAction` (`Report` or `Restore`, default `Report`) and `requiredInterfaces` |
| `Enrollment` | (none) | The operator's intent for one element: `source`, `sourceHandoff`, `paused`, `rebind` and `rolloutPolicyRef`. See [Enrolling an element](#enrolling-an-element) |
| `ReleaseAuthorization` | `FabricReleaseAuthorization` | `Release`, `EmergencyWithdrawal` or `DriftRestore`, a release ID and sequence, and deployment, revision and digest targets. A `Release` with `repair` set takes back what failed authorizations left behind (see [Repairs](#repairs)). A `Release` starts only while no other started one, and no `EmergencyWithdrawal`, is outstanding in the installation. An `EmergencyWithdrawal` can start beside a `Release` (see [Running a release](#running-a-release)). A `DriftRestore` is standing and is described under [Drift](#drift) |

**Naming and digests.**

- A revision's name is the element name plus the first ten hex digits of its **activation dependency digest**, which covers the target identity, the resolved configuration, the platform identity and the provider semantics version. Identical inputs always map to one object.
- The **rendered digest** is the SHA-256 of the canonical gNMI `SetRequest`, computed by the agent at staging (see [Staging a candidate](#staging-a-candidate)). The rollout manager copies it into the promotion, and the agent recomputes it before applying.
- Intent carries no secret material, so the rendered digest covers everything that is sent.
- A revision's `configuration` is `{"resources": [...]}`, with one entry of `apiVersion`, `kind`, `name` and `spec` per intent object, sorted by kind and then name. `semanticsDigest` is the SHA-256 of its canonical JSON, as `CanonicalJSON` in the [provider contract](provider-contract.md) encodes it.
- The activation dependency digest is the SHA-256 of the canonical JSON of an object with `target` (name, UID, serial), `platform` (name, UID, semantics version) and `semanticsDigest`.
- `inputs` lists the intent objects with their UIDs and generations and is in neither digest. Intent that returns to an earlier state gives the earlier revision's name, and if that revision still exists its `inputs` hold the earlier generations.

#### Resolving intent

The controller sets `IntentResolved` on each `NetworkElement`. It checks in this order and reports the first that fails:

| `IntentResolved` | Reason | Meaning |
|---|---|---|
| `False` | `SerialMissing` | `spec.serial` is not set |
| `False` | `ElementNotReady` | `Ready` is not `True` |
| `False` | `PlatformNotReady` | The platform does not exist or is not ready |
| `False` | `NotCovered` | An intent object sets a field the platform does not cover. The controller checks coverage again here, because an object's `Covered` condition can be out of date |
| `False` | `ReferenceNotFound` | An intent object names an object or an interface that the element does not have |
| `False` | `IntentContradiction` | Intent objects that are each valid contradict each other: a neighbor's keepalive is not less than the non-zero hold time it inherits from its peer group, or the reverse; two `Interface`s have the same `spec.name`; two `VLAN`s have the same `spec.vlanID`; or a policy term names a `CommunitySet` of the wrong `spec.type`. The message names every object involved |
| `False` | `RevisionTooLarge` | The revision would exceed 1 MiB or 4096 objects |
| `False` | `RevisionConflict` | A `ConfigRevision` with the expected name exists and holds something else. The controller does not change it, so this stays until the intent changes or that `ConfigRevision` is removed |
| `True` | `Resolved` | `status.currentRevisionRef` names the revision of the element's intent |

- `IntentResolved` does not affect `Ready`, so bad intent does not block a repair of the element.
- While `IntentResolved` is not `True`, `currentRevisionRef` keeps its last value, which can be for an earlier platform or serial.
- An element with no intent gets a revision with empty `resources`. That revision sets every physical port to the unused-port config, but like any other it reaches the element only through a release.

Whatever takes a revision from `currentRevisionRef` follows two rules:

- **Check `IntentResolved`, not only the ref.** Take a new candidate only while the condition is `True` for the element's current generation and the revision's `target` and `platform` match the element's.
- **Retry when a named revision is missing.** Cleanup can delete a revision between the moment a consumer reads its name and the moment the consumer's own reference to it is stored. Cleanup alone cannot close that window. After a consumer stores a reference it checks that the revision exists, and if not it reads `currentRevisionRef` again and starts over.

#### Revision cleanup

The controller deletes a revision it created once nothing names it. These fields keep a revision:

| Object | Fields |
|---|---|
| `NetworkElement` | `status.currentRevisionRef` |
| `ConfigDeployment` | `spec.candidateRevisionRef`, `spec.activeRevisionRef`, `spec.recovery.targetRevisionRef`, `status.appliedRevision`, `status.staged.revision`, and `revision` and `recoveryTarget` in `status.epochs` |
| `ActivationJournal` | `spec.committed.revision`, and `revision` and `recoveryTarget` in `spec.epochs` |
| `ReleaseAuthorization` | `spec.deployments[].revision` and `status.leftBehind[].revision`, while the release is outstanding |

- Before it deletes, the controller reads these objects from the API server, not from its cache. If a read fails, it deletes nothing.
- The controller marks its revisions with the label `comet.datumapis.com/managed-by: comet-controller` and never deletes one without it.
- Revisions have no owner references. Kubernetes would try to delete an owned revision together with its element, even one that is the recovery target of an activation in flight, and [admission](#admission) refuses deletes by the garbage collector. After an element is removed, the controller deletes its revisions by the same rules.

#### Staging a candidate

While a deployment is on `Shadow` or `Managed`, the agent compares its candidate with the element and sends no `Set`. It does so when the candidate, the element, its platform's declaration or the element's own config changes.

1. The agent reads the owned paths with gNMI `Get`.
2. The provider compiles the revision. The agent adds an operation for each interface that intent does not name: the unused-port config for an Ethernet port, and a delete for any other interface with config. An interface that exists only as state gets no operation, so it does not change the digest.
3. The agent refuses a request with a wildcard, an overlap, an `update` or `union_replace`, or a path that is never owned or not owned.
4. The agent hashes the request. The provider normalizes it and the element's config, and the agent compares the two.

**Digest form.** The rendered digest is the SHA-256, in hex, of canonical JSON: `{"operations":[{"op","path","encoding","value"}]}`, sorted by path. `op` is `replace` or `delete`, and a delete has no `encoding` or `value`. The form does not depend on the protobuf encoding. A change to it invalidates every digest in a promotion.

**What the agent refuses.** A refused candidate has no staged result, and the `Staged` condition names each field, path or interface, the first 20 in full and the rest as a count.

- **Owned config that no operation covers.** The request would leave it in place, so it could never appear in a diff. The condition names the subtree. The provider must render or delete it (see [provider-contract.md](provider-contract.md#owned-paths)), or the `Platform` must not own it.
- **An interface with no reported type** that intent does not name. The agent cannot tell a port from a logical interface, so it cannot choose between the unused-port config and a delete.

**The result and its generation change together.** One status update writes `status.staged` and `status.observedGeneration`, which is the generation that `staged` was computed for.

| Situation | `staged` | `observedGeneration` | `Staged` condition |
|---|---|---|---|
| The candidate is staged | New result | Current | `True` |
| Source `Baseline`, no candidate, or the candidate is refused | Cleared | Current | `False` |
| Paused, element not ready, or platform not supported | Unchanged | Unchanged | `False` |
| No session or subscription, a failed read or provider call, a missing revision, or config that keeps changing | Unchanged | Unchanged | `Unknown`; the agent tries again |

The condition always carries the current generation. So `staged` describes the current candidate and the element as last compared only when `status.observedGeneration` equals `metadata.generation` and `Staged` is `True`. Otherwise it is an earlier result. The agent only reports this. What a release or an enrollment requires of a result is in [Running a release](#running-a-release) and [Enrolling an element](#enrolling-an-element).

**A result stands for the element's current settings.** The agent stages only on a session that was opened with the address, serial and credentials the element has now. It checks this before it reads the element and again after the comparison, along with the element's readiness. If they changed, the result is dropped and the agent waits for a new session.

**Staging needs an `ON_CHANGE` subscription.** The agent subscribes to the owned paths first and reads afterwards, so it sees a change that arrives during the comparison and compares again. An element that keeps changing is compared less and less often, from 1 to 100 seconds apart, and holds up no other element. If an element refuses the subscription, nothing is staged for it and the condition says so. The agent does not fall back to polling, so an element whose software lacks `ON_CHANGE` for an owned path is not supported.

**Reading the diff.** The diff has one line per changed leaf: `+` for a leaf the request adds, `-` for one it removes and `~` for one it changes.

- It shows a value only for a leaf that the request sets. Any other value came from the element and reads `(value withheld)`.
- It shows a list key if the platform's owned paths or change classes name that key, as for a VLAN or a neighbor. If only the request names the key, the diff shows just the values the request has for it.
- An interface that the agent deletes is one `-` line for the whole interface, also if its config holds only defaults, plus a line for each leaf that is not a default.
- `[#=2]` is the second entry of a list whose entries have no key.
- A leaf at its default, or one that repeats its list entry's key, is no difference.

**Staged status is bounded.** `ConfigDeployment.status.staged` carries the change class, the rendered digest, a per-path summary and a redacted diff.

- The summary has up to 512 paths and 128 KiB, the most disruptive first, each path up to 1024 bytes.
- The diff has up to 64 KiB, cut at a line, and each value up to 1 KiB.
- `diffTruncated` is set when anything was cut. The class covers every change, those cut included.

`comet element diff` shows the full diff.

## Platform providers

Everything vendor-specific lives in a **platform provider**: a separate process, built from a private repository, that the agent and the CLI call over gRPC. comet holds the core, the provider contract and a conformance kit, and names no vendor. Which network vendors Datum runs is operational data, and keeping provider code, images, fixtures and lab topologies private keeps it out of public code, docs and PRs.

### Contract

The provider is a pure function service. It has no element access, no credentials, no clock and no state, and the same input always gives the same bytes.

It has four calls. Everything else a provider knows is declared as data in `Describe`, so it can be reviewed and tested as tables and evaluated by comet's core. The contract is published as the Go package `pkg/provider/v1alpha1`, and [provider-contract.md](provider-contract.md) states how it is versioned.

| RPC | In, out |
|---|---|
| `Describe` | Returns the provider's declaration (below) |
| `Compile` | Resolved typed config and `Platform.parameters`. Returns `replace` updates per owned subtree, or refusals by field |
| `Import` | The element's config under owned paths. Returns typed resources plus refused leaves |
| `Normalize` | Element notifications. Returns canonical form, so defaults and ordering an element shows are not diffs or drift |

**The declaration** `Describe` returns, per platform it serves:

| Declared | Used by the core to |
|---|---|
| Name, semantics version, and the models, OS trains and gNMI capabilities it supports | Decide whether an element is supported, with no provider call |
| Coverage: every typed field it can render | Refuse an uncovered field early (see below) |
| Ownable paths: every subtree it can render in full | Check a `Platform`'s `ownedPaths` |
| Change-class table: path patterns mapped to a class | Classify a staged diff |
| Health table: for peers and interfaces, the subscription paths and the values that mean up | Build subscriptions and judge health |
| Unused-port config: the exact config a physical port that no `Interface` names is set to, such as admin down with no addresses and no switchport | Render ports intent does not name (see [Ownership of element config](#ownership-of-element-config)) |
| Transports its output is for | Refuse a `Platform` whose transport the agent does not have |

**Transport-tagged output.** `Compile` and `Import` carry their device payload in a wrapper that names its transport. The only transport in this design is gNMI, with the gNMI protos as the payload. The wrapper exists so that a second transport, such as NETCONF for a commit step, is an addition and not a contract break. Typed config crosses the contract as canonical JSON.

**Coverage is visible before staging.** The agent publishes each provider's declaration to `Platform.status`. From there:

- A `Platform` is `Ready=False` until its declaration matches it, and no revision is created for its elements until then (see [Platform readiness](#platform-readiness)).
- Admission refuses an intent object that sets a field the element's platform does not cover. It checks a create, and an update that changes `spec`, once the element and its platform are both ready.
- Every intent object has a `Covered` condition, which the controller re-evaluates when the platform's declaration changes and when the element moves to another platform (see [Coverage of intent](#coverage-of-intent)).

Admission cannot check a `Platform` against the declaration, because the declaration is published to the status of a `Platform` that already exists. So it refuses only what the spec alone shows to be wrong: a path that does not parse, and an owned path that conflicts with a never-owned one.

#### Platform readiness

The controller sets `Ready` on each `Platform`:

| `Ready` | Reason | Meaning |
|---|---|---|
| `False` | `DeclarationMissing` | The agent has not published a declaration |
| `False` | `SemanticsVersionMismatch` | The declaration's semantics version is not the one the platform pins |
| `False` | `PathsNotOwnable` | An owned path is not at or under an ownable path. The message names up to 10 such paths and counts the rest |
| `True` | `DeclarationMatches` | None of the above |

#### Coverage of intent

The controller sets `Covered` on each intent object:

| `Covered` | Reason | Meaning |
|---|---|---|
| `Unknown` | `ElementNotFound`, `PlatformUnresolved`, `PlatformNotFound` or `PlatformNotReady` | The element has no ready platform to check against yet |
| `False` | `NotCovered` | The message names each uncovered field as `<field>: not covered by <platform>` |
| `True` | `Covered` | The platform covers every field the object sets |

- `Covered` needs a ready platform, not a ready element. Admission needs both. So intent for an element that is not ready for another reason, such as missing credentials, is admitted and shows `Covered=False` if it sets an uncovered field.
- Intent admitted before its platform was ready is checked when the platform becomes ready. It stays stored and shows `Covered=False`.
- An update that leaves `spec` unchanged is always admitted, so labels and finalizers can change on an object whose platform no longer covers it.
- `spec.networkElementRef` is not part of coverage, because no provider renders it. A field the API server fills in with a default counts as set.

#### Owned and never-owned paths

An owned path is replaced as a whole. It conflicts with a never-owned path when the two can name the same node, unless the never-owned path excludes whole entries from a list the owned path names with `*`:

| Owned | Never-owned | Result |
|---|---|---|
| `interface[name=*]` | `interface[name=mgmt0]` | Accepted. Every interface but `mgmt0` is owned |
| `interface[name=*]/config` | `interface[name=mgmt0]` | Accepted. It excludes that entry |
| `interface[name=*]` | `interface[name=mgmt0]/config` | Refused. The never-owned path is deeper, so replacing the entry would erase it |
| `interface[name=eth0]` | `interface[name=*]/state` | Refused. Replacing `eth0` would erase its state |
| `interface` with no key | `interface[name=mgmt0]` | Refused. The owned path names the whole list, and replacing that would erase `mgmt0` |

**Schema validation at staging.** `Compile` validates what it renders against the platform's YANG models before returning it, so a bad value is caught when a revision is staged, before any release, and not when the element rejects the `Set`. A failure is a refusal by path with the schema's reason. It covers types, ranges, enumerations, patterns, mandatory leaves and references to objects that do not exist.

It is the middle of three checks: admission validates the shape of intent, the provider validates the rendered config against the vendor's schema, and the element still has the last word. Schema validation cannot see hardware limits or checks an element runs only at commit.

The provider must validate against the models of the OS train the element reports, including the vendor's published deviations. How a provider does it is private to the provider: generated bindings, or a schema service such as SDC's, which runs standalone and validates offline.

**OpenConfig or native paths.** The provider chooses per construct and records the choice in its conformance matrix. The rule is OpenConfig where a lab round trip (set, get, normalize, compare) is clean, and a vendor-native origin otherwise. A provider must not send an OpenConfig `replace` to a subtree where the platform would erase config that OpenConfig does not model.

### What the core keeps

The agent keeps everything that touches an element or changes state: gNMI sessions, mTLS and credentials, the `Set` transaction and commit-confirmed, the never-owned-path check on every `SetRequest`, digests, the journal, stabilization and recovery.

A faulty or compromised provider can propose a wrong `SetRequest`. It cannot reach an element, read a credential, skip the never-owned check, or get anything applied that was not staged, shown in the diff, released and re-rendered to the same digest.

### Running providers

- **In a cluster:** each provider is its own Deployment (`comet-provider-<name>`, 2 replicas, stateless) behind a ClusterIP Service the agent calls over mTLS. It is a separate pod, not an agent sidecar, so its NetworkPolicy can deny all egress and its ServiceAccount can have no RBAC. A sidecar would share the agent's network namespace and its element reach.
- **Images** come from a private registry and are pinned by digest in the deployment repo.
- **Address:** the agent connects to `<spec.provider>.comet-system.svc` on port 9443, or on the port in its `--provider-port` flag, which holds for every provider. So the Service must use that port, its name must be a single DNS label, and the provider's serving certificate must carry that DNS name. The agent's client certificate, its key and the providers' CA are files named by `--provider-tls-cert`, `--provider-tls-key` and `--provider-ca`. The agent reads them again for each connection.
- **Declarations:** the agent calls `Describe` on every new connection and publishes the declaration each `Platform` names.
- **Version check:** the agent compares the provider's reported semantics version with the `Platform` before using it. It publishes no declaration of another version.
- **What is not published:** a declaration of another semantics version, one the provider does not make or makes twice, and one over 512 KiB. A declaration published earlier is withdrawn then, so the `Platform` is `Ready=False` with reason `DeclarationMissing`. The agent logs the `Platform`, the provider and the reason.
- **A provider that is down** only stalls staging and activation. Committed element config is unaffected, and its published declarations stay.
- **On a workstation:** the CLI starts a provider binary as a local subprocess over a Unix socket, named in the CLI's configuration.

**After an OS upgrade.** Upgrading an element's OS is out of scope. comet's only part is what it does when an element reports an OS train its `Platform` does not cover: the agent sets `PlatformSupported=False`, stages and applies nothing, and leaves the element's config alone. Pointing the element at the `Platform` for its new train is a normal reviewed change in the deployment repo, made as part of the upgrade.

An element's OS version must equal one of the OS trains in the declaration. The element's model and gNMI capabilities are declared but not checked yet.

**Upgrading a provider.** A change to rendered output is a new semantics version and therefore a new `Platform` object and new revisions for its elements. Those revisions go through staging and release like any change, and are expected to stage as `NoChange` when only the provider's internals changed.


### Testing without naming a vendor

comet ships `platformtest`, the conformance kit every provider must pass:

- Import-to-compile parity on fixtures.
- A refusal by name for every field the provider does not cover.
- Refusal of never-owned paths.
- Normalization idempotence.
- Determinism: the same input gives the same bytes.
- Schema validation: fixtures with an out-of-range value, a missing mandatory leaf and a dangling reference are each refused by path.
- Declaration consistency: `Compile` refuses exactly the fields the declared coverage leaves out, emits only declared ownable paths, and every path it emits has a change class.
- Import refusal: `Import` returns every element leaf it cannot represent as a refused leaf, with its value and a reason, and leaves it out of the typed config.

comet also ships a reference provider that speaks plain OpenConfig to an in-memory fake gNMI target. comet's own tests exercise the agent, journal, recovery and safety checks against those, with no real network OS. Vendor providers run the same kit and the containerlab suite in their private repository's CI.

**Platform acceptance.** A provider may declare a platform supported only when its lab suite, run against that platform's real or virtual image, shows all of the following:

- **Atomic `Set`.** A `SetRequest` whose last operation is deliberately invalid leaves the running config unchanged.
- **Safe replace.** Replacing each owned subtree leaves config outside it untouched, including config set outside OpenConfig in a neighbouring subtree.
- **Round trip.** Each covered construct imports, compiles and reads back with an empty diff, on the origin the provider chose for it.
- **Persistence.** An applied `Set` survives a reboot with the baseline's settings.
- **Interfaces leaving intent.** Deleting an `Interface` for a physical port sets that port to the unused-port config, and deleting one for a logical interface removes it. Recovering from a revision that configured a previously unused port, or added a logical interface, returns the port to the unused-port config and removes the logical interface. In each case the read-back matches the recovery revision with an empty diff.
- **Commit-confirmed, if declared.** With a commit pending, a `Set` without the extension is refused, the extension's cancel action restores the previous config, and a lapsed rollback duration does the same.

A platform that fails the first two is not supported over gNMI. It needs another transport, which the transport-tagged output allows for without a change to the core.

## The SSH tool

comet's existing SSH commands move to a separate binary, **`comet-ssh`**, delivered as an extra that the core does not depend on. The `comet` binary becomes the operator's CLI and speaks only gNMI.

| | `comet` and the operator | `comet-ssh` |
|---|---|---|
| Purpose | Apply typed configuration under a release | Run commands across elements and save their running configs |
| Transport | gNMI with mutual TLS | SSH through the system OpenSSH client |
| Which elements | `NetworkElement` objects, from Fleet | An inventory file, generated from the same objects by `comet element export` |
| Vendor knowledge | Private providers | Its own **SSH platforms** file of scrapligo definitions |
| Safety model | Staged diff, release gate, health-gated commit, rollback | None: it runs what it is given |

- **Commands:** `comet-ssh exec` and `comet-ssh config`, the current `comet exec` and `comet config` unchanged in behavior. The rename is a breaking change for anyone scripting the old names.
- **Separation in the code:** `cmd/comet-ssh` and `internal/sshtool` hold the SSH driver, the file inventory and the SSH platforms loader. Nothing under the core's packages imports them, and they import nothing from the core. The export command writes the inventory format without importing the SSH packages. scrapligo stays in the module but is linked only into `comet-ssh`.
- **One inventory, exported.** `comet element export` reads the `NetworkElement` objects and their resolved settings, and writes an inventory file in the format `comet-ssh` reads. The two tools share that file format and nothing else.

  | In the SSH inventory | Taken from |
  |---|---|
  | Host | The resolved management address |
  | Groups, for `--limit` | Site, role and failure domain |
  | Platform name | The name of the element's `Platform` |

  - The SSH platforms file defines its platforms under the same names as the operator's `Platform` objects. Both are private config in the deployment repo.
  - SSH usernames, keys and ports are not exported. They come from the operator's own SSH configuration.
  - `comet-ssh` never reads the cluster. It runs from the last exported file, so it still works when the cluster or the path to it is down. The file is as fresh as its last export, and the deployment repo can regenerate it on every change.
  - Elements that are not `Ready`, or are `Retired`, are left out. A hand-written inventory file still works, for a lab or an element comet does not manage.
- **Status:** maintained, not extended. It gets security and dependency fixes, and no features that overlap the operator.
- **Same public-repo rule:** it names no vendor.
- **Not a way around the operator.** A change made over SSH on an owned path is drift like any other hands-on change, and is kept only by pausing, importing and releasing it (see [Drift](#drift)).

## Ownership of element config

A switch's config is mostly not modeled, and a full-root `replace` would erase what the models do not cover. Ownership is therefore by path:

- Each `Platform` lists `ownedPaths`. They are every interface except the never-owned management interface, VLANs, the default network instance's BGP protocol, routing policy and defined sets, and the default network instance's static routes.
- A revision's `SetRequest` is one `replace` per owned subtree, each interface being its own subtree. Replacing the subtree is what removes config that disappeared from intent. Nothing outside owned paths is ever sent.
- **Every interface is owned, named or not.** A physical port that no `Interface` names is rendered to the platform's declared unused-port config. A logical interface (aggregate, loopback, subinterface, SVI) that no `Interface` names is deleted. So the owned set is the same for every revision of an element, and an interface never leaves it: deleting an `Interface` returns the port to the unused-port config or removes the logical interface, and the staged diff shows it.
- `neverOwnedPaths` (management interface and VRF, AAA, users, gNMI and SSH servers, syslog, NTP, SNMP) are enforced twice: the provider must not emit them, and the agent rejects a `SetRequest` that touches them before sending it.

**Relationship to the baseline.** The baseline owns every path comet does not. Nothing the element needs to stay reachable may sit on an owned path.

Reloading an element's baseline config reverts its owned subtrees. comet treats that like a lost journal: the agent sees the element differ from its committed revision, marks the deployment `Degraded`, and a release reactivates the committed revision. Whatever produces the baseline never depends on comet's compiler.

**Baseline prerequisites.** Each platform's baseline must provide:

- The gNMI server, enabled with mutual TLS, and the trust anchor for the agent's client certificate.
- The agent's account and its authorization.
- Persistence of a gNMI `Set` across reboot, on platforms where a `Set` is not saved by default.
- An OS release that includes the fix for any published advisory on gNMI authorization under mutual TLS.
- **Out-of-band management.** A dedicated management interface in its own management network instance (VRF), both never owned, carrying the agent's gNMI session. Elements reachable only in band, through the default network instance, are not supported.

**The agent verifies out-of-band management before enrollment.** At the `Baseline` stage the agent reads the element's interface and network-instance state over gNMI and checks that the address its session connects to is on an interface under `neverOwnedPaths`, in a network instance that is also under `neverOwnedPaths` and is not `default`. Until it passes, the element is `Ready=False` with reason `InBandManagement`, and no deployment can leave `Baseline`. The agent repeats the check before every activation, so a baseline that later moves management in band stops activations.

The agent writes the result to the element's `OutOfBandManagement` condition, and the controller derives `Ready` from it. The check is strict:

- It looks for the IP address the connection reached, on every subinterface, IPv4 and IPv6. Every interface that holds the address must pass.
- A `Platform` without `neverOwnedPaths` fails, and so does an interface the element reports in no network instance.
- A network instance whose OpenConfig type is `DEFAULT_INSTANCE` counts as the default one, whatever its name.
- Every network instance that holds the interface must be at or under a never-owned path, such as `/network-instances/network-instance[name=mgmt]`. A path below the instance does not count, because comet could still own the rest of it. So a `Platform` names both the management interface and its instance.
- The agent reads an instance that the element lists only in state, without config, if a never-owned path names it. It does not see one that no path matches, or only one with a `*`. If that is the interface's only instance, the check fails. If the interface is also in a never-owned instance, the check passes without the second one.

The agent runs the check once for each session, because a change of the management address ends the session. The result counts only while the element's current settings are the ones the session was opened with: the reach settings in `status.resolved`, the serial, the element's UID and the contents of the Secrets. The controller must also have resolved the current spec. Until then the agent reports `OutOfBandManagement` and `PlatformSupported` as `Unknown` with reason `CheckPending`.

Two cases can leave `Ready` true for longer than the check allows. After a binding changes the address, the earlier result counts until the agent's next write, because the controller writes the new address and `Ready` together. An address that moves in band without ending the session keeps its earlier result. The agent therefore repeats the check on the live session before it accepts each epoch (see [Accepting an epoch](#accepting-an-epoch)), so that neither case reaches a `Set`.

A failed read is retried. At most 16 elements are checked at once, for at most 30 seconds each, so a slow element does not hold up the others.

`OutOfBandManagement` is `Unknown` while there is no session, and a missing or unknown result counts as not passed. So does a result for an earlier generation of the element's spec, which can come from the agent of a site the element has left. `Ready` has the reason `InBandManagement` in every case, and its message tells an element that failed the check from one that was not checked. So an outage pauses new revisions for the element. It does not withdraw the current one: `status.currentRevisionRef` keeps its value.
## Activation

```mermaid
sequenceDiagram
  autonumber
  participant R as Rollout manager
  participant D as ConfigDeployment
  participant A as comet-agent
  participant N as Element (gNMI)
  R->>D: candidateRevisionRef = rev-b
  A->>A: Render rev-b through the provider, compute rendered digest
  A->>N: Get owned paths
  A->>D: status.staged with diff, change class, rendered digest
  R->>R: Release authorizes rev-b and failure-domain budget is free
  R->>D: activeRevisionRef = rev-b, epoch+1, digests, authorizationRef, recovery = rev-a
  A->>A: Re-render, check authorization, digests, UID and never-owned paths
  A->>A: Journal epoch Accepted
  A->>N: Set (replace per owned subtree), with commit-confirmed where supported
  A->>A: Journal Applied
  A->>N: Subscribe ON_CHANGE for required peers, interfaces and owned config
  alt Healthy through stabilizationSeconds
    A->>N: Confirm commit (if commit-confirmed)
    A->>A: Journal Committed
    A->>D: status.appliedEpoch, revision and digest, Programmed=True
  else Health check failed, apply failed or timed out
    opt Commit-confirmed and the commit is pending
      A->>N: Cancel commit
    end
    A->>N: Get owned paths
    opt Owned paths differ from rev-a
      A->>N: Set rev-a (recovery target)
    end
    A->>N: Get owned paths, compare with rev-a
    A->>A: Journal Recovered
    A->>D: Degraded, epoch spent
  end
```

- **Epochs.** A retry of the same revision is a new epoch, and a failed epoch is never retried silently. The agent binds its journal to the deployment UID. A recreated deployment gets `RecoveryConflict` until `spec.rebind` names the old UID. The rebind then binds the journal to the new UID and resets its high-water mark, so the new deployment's epochs start again from zero.
- **Change class.** The core classifies the staged diff from the provider's declared table, as `NoChange`, `NonDisruptive` (descriptions, policy edits that soft-reconfigure), `SessionReset` (peer ASN, address, auth), `InterfaceFlap` (MTU, LAG membership, IP) or `Disruptive`. The longest pattern that matches a changed path decides its class. Of equal matches the more disruptive one counts, and a path that no pattern matches is `Disruptive`. A changed path is at least `NonDisruptive`, even if its pattern says `NoChange`. Authors see the class before a release is cut. A rollout policy can require releases containing `InterfaceFlap` or worse to name each failure domain explicitly.
- **Health.** Every required peer `ESTABLISHED`, every required interface oper-up, and no change on an owned path other than the one the agent made, all held for `stabilizationSeconds`. A newly added peer is not required until it has been `ESTABLISHED` once, so adding one end of a session does not fail while the other end does not exist yet. These signals come from `Subscribe` streams. The only timers are the stabilization window, the apply timeout, the commit-confirmed rollback on the element and the backoff before a lost subscription is opened again (see [Applying an epoch](#applying-an-epoch)).
- **Recovery** restores a named revision, not a snapshot. Every revision of an element owns the same subtrees, including every interface, and each is replaced wholesale, so applying the recovery revision restores them exactly: a port the failed revision configured returns to the unused-port config, and a logical interface it added is removed. Where a commit-confirmed commit is still pending, the element refuses any other `Set` with `FAILED_PRECONDITION`, so the agent first sends the extension's cancel action, which restores the previous config itself. In every case the agent then reads the owned paths, sends `Set rev-a` only if they differ, and records `Recovered` only once a read matches `rev-a`. A recovery whose read does not match leaves the deployment `Degraded` with reason `RecoveryUnverified`. `revokedPrefixes` carries over from fabric, so a rollback can never re-originate a withdrawn prefix unless a later release lifts it (see [Announcing a prefix again](#announcing-a-prefix-again)).
- **Pausing.** `ConfigDeployment.spec.paused` stops staging, new promotions and drift restore for one element. It is the switch an operator uses during hands-on work, set through the element's `Enrollment`. A pause starts nothing new but does not abort the epoch in flight: an epoch the agent has already accepted runs to commit, or rolls back, through the normal health checks, and nothing is cut off mid-`Set`. Unpausing and promoting are separate writes, so a promotion never lands in the same update that lifts a pause. A pause that comes after a release has started, but before it promotes that element, fails the release, because the release can no longer finish as authorized.

### Accepting an epoch

The agent decides on each deployment's active epoch before it sends anything, and reports the answer in the `Accepted` condition, whose `observedGeneration` is the generation it decided for. An epoch it accepts goes to the `Applier`, once, which applies it as [Applying an epoch](#applying-an-epoch) says. comet-agent always registers its `Applier`. An agent without one, which only tests build, creates and binds journals by the rules below, which touches only the API server, reports `ActivationNotSupported` for every deployment, and does nothing else.

**The journal comes first.** One `ActivationJournal` per element, named after it and bound to a deployment UID and the cluster ID, the UID of the `kube-system` namespace.

- With no journal, the agent creates one only for a deployment at epoch zero. A promoted deployment gets `JournalMissing` until it is adopted (see [State and recovery](#state-and-recovery)), because an empty journal would accept a spent epoch again.
- A journal bound to another cluster, or to another deployment UID that `spec.rebind` does not name, gives `RecoveryConflict=True`. A rebind is one write: it binds the new UID and the element the deployment names, resets `highWater`, and drops `epochs` and `refused`, and it carries `committed` over. While an epoch of the old deployment is pending, the agent writes nothing and says so in `RecoveryConflict`.
- An epoch the journal holds is accepted, whatever its stage, and nothing is checked or applied again. So a pause does not stop it, and after a restart a committed or recovered epoch still reads as accepted.

**Then the checks.** In this order, the first that fails decides:

| Reason | Final | Meaning |
|---|---|---|
| `WaitingForPromotion` | no | Epoch zero |
| `PromotionRefused`, `DigestMismatch` | yes | The journal's `refused` record for this epoch, reported again |
| `EpochSpent` | no | At or below `highWater` with no record, such as after an adoption. A spent epoch at or below `spec.managedFromEpoch` reports this too, because this row comes first |
| `EpochPending` | no | An earlier epoch has no outcome yet |
| `NotManaged`, `Paused` | no | The source is not `Managed`, or the deployment is paused |
| `PromotionRefused` | yes | At or below `spec.managedFromEpoch` |
| `PromotionRefused` | yes | The authorization, read from the API server, is missing or has another UID |
| `AuthorizationKindUnsupported` | no | The authorization has a type that this agent cannot check. An agent that can may still accept the epoch |
| `PromotionRefused` | yes | The authorization is a `DriftRestore` whose selector does not match the deployment, or the promotion is not the revision and digest of the journal's `committed` entry (see [Drift](#drift)) |
| `PromotionRefused` | yes | The authorization does not list this deployment's name and UID with the promoted revision and digest |
| `DigestMismatch`, `PromotionRefused` | yes | The revision has another digest, or was made for another element UID or serial |
| `PromotionRefused` | yes | A return to a previous revision (below), or a drift restore, that originates a prefix in the promotion's `revokedPrefixes`, read live. The rollout manager checks only the revision its release names, so a withdrawal between that commit and the return would otherwise be undone |
| `RevisionNotFound`, `RevisionMismatch`, `ElementNotReady`, `PlatformNotSupported`, `NoSession`, `ProviderUnavailable` | no | What staging reports for the same cause |
| `InBandManagement` | no | The out-of-band check, repeated on the live session, fails. It comes before the render, so an element that moved in band is never refused for the config that came with the move |
| `ReadFailed`, `CompileRefused`, `RequestRefused` | no | What staging reports for the same cause |
| `DigestMismatch` | yes | The revision, rendered for the element as it is now with the same `render.Render` as staging, has another rendered digest than the promotion |

- **Final means never.** Before it reports `PromotionRefused` or `DigestMismatch`, the agent raises `highWater` to the epoch and records `refused` in the same journal write, so the epoch can never be accepted later. Every other reason can pass and leaves `highWater` alone. A missing authorization is final only after a read from the API server, not from a cache, finds none.
- **A return under the same release.** A failure domain that rolls back (see [Failure domains](#failure-domains-one-at-a-time-all-or-nothing)) promotes a member's previous revision under the release that replaced it. The agent accepts that only from the journal's committed entry: an epoch of this deployment, committed since it last moved to `Managed`, under the same authorization, whose revision the release names and whose recovery target is the promoted revision. The promoted revision must also originate no prefix the promotion revokes, by the same rule the rollout manager applies to a release's own revision; `recovery.revocations` is not consulted.
- **Two passes.** The agent reads the deployment, the authorization and the element from the API server before it reads the element over gNMI, renders and checks management, and again after. If the deployment, the element, its platform or the session changed, it starts over. A final reason from the first pass is recorded only when the second pass finds nothing changed and the authorization and revision checks agree, so a change between the passes never spends an epoch.
- **One writer.** `Accepted` is an update of the journal as the agent read it, with `highWater` at the epoch, the epoch's revision, digests, authorization, recovery target and its own `revokedPrefixes`. Of two agents that check one epoch, the second update fails and that agent applies nothing.

**What the deployment's status shows.** `boundDeploymentUID`, `clusterID`, `journalHighWater` and `epochs` come from the journal, the last two only while it is bound to this deployment. The `applied` fields come only from a commit recorded under this deployment's UID, so after a rebind they stay empty until the first commit, also when the carried commit has the same epoch number. While the journal is missing, status keeps what it last reported, because adoption starts from it. `effectiveSource` is the source the agent acts on: `Managed` while `spec.source` is `Managed`, and also after it has left `Managed` while an epoch is still pending in the journal or a worker of this agent still holds one. It names the new source only once the agent has stopped writing the element. Empty means the agent has not reported it.

### Applying an epoch

The `Applier` in `comet-agent` runs each accepted epoch in a goroutine of its own, on the leader only, so a long `Set` or stabilization window never holds up a reconcile. It keeps no state the journal does not hold. It times every wait on the agent's clock.

**Settings.** The `Applier` has three settings of its own, all about health after the commit (see **Hold-down** and **Flapping** below). They are the comet-agent flags `--hold-down` (default 30 seconds), `--flap-count` (default 3, at least 2) and `--flap-window` (default 10 minutes). A zero hold-down or flap window means the default. A negative value, or a flap count below 2, stops the agent at startup with exit code 2.

1. **Commit-confirmed or not.** The agent adds the commit-confirmed extension only where `Platform.commitConfirmed` is true and the recovery target is eligible: named, not retired, present with the digest named, made for the bound element UID, and originating no prefix the promotion revokes. The commit ID is `comet-<deployment UID>-<epoch>`, and the rollback duration is `stabilizationSeconds` plus `applyTimeoutSeconds`, so the element rolls back if the agent has not confirmed by the end of the window and one apply timeout. `RequiresAgentRecovery` is `False` with reason `CommitConfirmed` when the extension is sent, and otherwise `True` with reason `CommitConfirmedUnsupported` or `NoEligibleRecovery`. The extension is not part of the rendered digest.
2. **Established peers first.** Before the `Set`, the agent subscribes `ON_CHANGE` to the health table's peer leaves and waits for the first full update, within `applyTimeoutSeconds`. Each watched peer that update reports `ESTABLISHED`, and that `establishedPeers` does not already hold, is seeded. A `Set` that touches a neighbor often resets its session, sometimes more than once, so the window does not require a seeded peer while it runs. It ends healthy only at a moment when every seeded peer is `ESTABLISHED`. A seeded peer still down once `stabilizationSeconds` and one `applyTimeoutSeconds` have passed since the `Set` fails the health check, and the reason names it. So an epoch that breaks a peer that was up before it is not committed. After the commit, `establishedPeers` holds the peer, and it is required like any other. A peer `establishedPeers` holds from an earlier epoch is required from the start, as step 5 says. The agent watches only the revision's neighbors whose address `activation.requiredPeers` names, so a peer the revision removes is not seeded. A subscription that ends on a live session is opened again with backoff. The epoch was checked on one session: the OS version, the out-of-band check and the rendered digest hold for it alone (see [Accepting an epoch](#accepting-an-epoch)). So if that session ends before the `Set`, the agent records `ApplyFailed`, saying that the session ended before the `Set` and that nothing was sent to the element, and never sends the epoch on the next session. If no subscription has synced when the apply timeout ends, the agent cannot judge the epoch's health and sends no `Set`: it records `ApplyFailed`, saying that the health subscription did not sync within the apply timeout and that nothing was sent to the element. It also sends no `Set`, and records `ApplyFailed` with the count, when the peers it would record number more than the 256 `establishedPeers` holds. In each of these three cases the same write that records `ApplyFailed` sets the epoch's `notSent`, which the deployment's `status.epochs` repeats. Nothing sets it before a `Set`, so an epoch that reached its `Set`, or that an agent left `Accepted` (step 4), never has it, and an entry without it reads as sent. That includes every entry journaled before the field existed. The stabilization window and the commit-confirmed rollback duration count from after this read.
3. **One `Set`, bounded by `applyTimeoutSeconds`.** A refusal, no answer within the timeout, or a connection lost before the answer records `ApplyFailed`, and the agent never sends the epoch again. The element may hold it, so recovery compares the element with the revision rather than assuming either. The detail says which of the three it was, never what the element said. A success records `Applied`.
4. **An agent that stops mid-`Set`.** An epoch still `Accepted` when no worker of this agent runs it was sent by an agent that stopped before it recorded the answer. It is recorded `ApplyFailed` without a second `Set`, for the same reason, also when the deployment has moved on to a later epoch. A new epoch accepted while the last epoch's worker is still writing its outcome waits for that worker to stop, and is then applied.
5. **Health.** The agent subscribes `ON_CHANGE` to the platform's health table, one path per required peer and interface, because the agent never asks an element for a wildcard path, and to the owned config. The window starts once both subscriptions have sent their first full update. A required interface is one `activation.requiredInterfaces` names. Every rule of the table for a peer or an interface must say it is up, and a subject missing from operational state is not: a delete the element reports for a watched leaf, or for any node above it such as the neighbor's list entry or the whole list, leaves it missing. The peers the agent watches are the revision's neighbors whose address `activation.requiredPeers` names, and each is required once it has been `ESTABLISHED`, in this window or in an earlier epoch as `establishedPeers` records. A peer seeded before the `Set` is required only when the window ends, as step 2 says. Any change on an owned path ends the window as unhealthy if the config no longer renders as `NoChange` against the revision. An interface that the request deleted, such as a loopback that drift added, is no change once it is gone, and is one if it comes back. A change to operational state does not. A comparison the agent cannot make, because the read fails or the provider does not answer, is no change: the agent compares again with backoff, and the window cannot end healthy until it has. Still not judged once `stabilizationSeconds` and one `applyTimeoutSeconds` have passed since the `Set`, on the agent's clock, the change fails the health check, as an unknown subject does, and so does a config subscription that has not synced. A health subscription gets one `applyTimeoutSeconds` more: one that has not synced once `stabilizationSeconds` and two `applyTimeoutSeconds` have passed since the `Set` fails the health check, so an epoch without commit-confirmed is never left waiting without end. A window that starts later, after a reconnect, gets one `applyTimeoutSeconds` of its own for each. A lost subscription is opened again with backoff; the window restarts, and the out-of-band check runs again first.
   With commit-confirmed, the window and the confirmation must end before the element's rollback does. The agent counts the rollback duration on its own clock from just before the `Set`. If it ends first, even in a window that restarted, the health check fails and the agent never confirms late. A confirmation that loses its connection goes out again on the element's next session while time remains, since its commit ID derives from the deployment and the epoch.
6. **Commit.** Healthy through the window, the agent confirms the commit where it sent the extension, then records `Committed` with `committed` under the bound deployment UID. `Programmed` and `Ready` turn `True` with reason `Committed`. A health check that fails inside the window leaves the epoch `Applied`, uncommitted, with the reason in its detail, and recovery picks it up from there (see [Recovering an epoch](#recovering-an-epoch)).

**`establishedPeers`** in the journal records each peer seen `ESTABLISHED` before the `Set` or in the window, by address and, for an unnumbered or link-local session, interface. A later epoch that watches such a peer requires it from the start, so a peer that worked before and is down after a change fails the change even across an agent restart. The agent drops a peer once it leaves the config, also when it cannot read the health table, and a rebind keeps the list. The list holds 256 peers: an epoch that would record more before its `Set` is never sent (step 2), and one that would record more after its window fails its health check rather than commit. The health table and `activation.requiredPeers` key peers by address only, so two sessions to one link-local address on different interfaces are stored apart but share one observed state: if either is `ESTABLISHED`, both count as up, and naming the address in `requiredPeers` requires both.

**`Programmed` and `Ready`** follow the active epoch's journal stage:

| Reason | Status | Journal stage |
|---|---|---|
| `Applying` | `False` | `Accepted`, or `Applied` and still in its window. An epoch left `Applied` by an agent that stopped says so, and recovery takes it over |
| `HealthCheckFailed` | `False` | `Applied` with a detail: the health check failed inside the stabilization window, so the epoch was not committed and goes to recovery |
| `FailedEpoch` | `False` | `ApplyFailed`: the `Set` failed, or the agent sent none because the session ended, the health subscription did not sync, or the element had more established peers than the journal records (`notSent`) |
| `Committed` | `True` | `Committed` |
| `Recovered` | `False` | `Recovered`: a read confirmed the element is back on the recovery target, or, with `notSent`, the agent sent the element nothing for the epoch |
| `NoEligibleRecovery`, `RecoveryUnverified` | `False` | `Degraded`, for the reason below |

`HealthCheckFailed` is only for an epoch that never committed. After the commit, `Programmed` stays `Committed`, and the agent keeps judging the committed epoch's health with the same judge and health table as the window. It subscribes to the health table only, never to the owned config, and never sends a `Set` or recovers the epoch. `Ready` then says what it sees:

| `Ready` reason | Status | When |
|---|---|---|
| `Committed` | `True` | Every required peer and interface is up on a live subscription |
| `Unhealthy` | `False` | A required peer or interface is not up, or is missing from operational state, on a live subscription, and has stayed so for the hold-down. Or health has failed the flap count of times within the flap window, and has not held since for the flap window |
| `SubscriptionPending` | `False` | The subscription has not synced yet, or it has synced and a hold-down runs that began while `Ready` said `SubscriptionPending` |
| `SubscriptionFailed` | `False` | The subscription ended. The agent subscribes again with backoff |
| `NoSession` | `False` | The agent holds no verified session to the element |
| `PlatformNotSupported` | `False` | The agent cannot build the health table's watches: the platform's declaration cannot be read or has no rule it can judge, or the element's `Platform` or the committed `ConfigRevision` does not exist. It holds no subscription |

Only `Unhealthy` is a loss of health. The other `False` reasons mean the agent cannot see, and the rollout manager waits. The required peers after the commit are the journal's `establishedPeers` that the activation requires, and nothing else: a peer first seen `ESTABLISHED` after the commit is not required, so the verdict is the same after an agent restart. A peer that was up before an epoch is in the list even when the epoch's `Set` breaks it, because the agent reads the `ESTABLISHED` peers before the `Set` (step 2 of [Applying an epoch](#applying-an-epoch)): unless the window sees it `ESTABLISHED` again, the window fails, and the epoch is never committed.

**Hold-down.** Unless the member flaps (see **Flapping** below), the agent writes `Unhealthy` only once a failure has held without a break for the hold-down, the `Applier` setting of that name (30 seconds by default), timed on the agent's clock. Until then `Ready` keeps its previous status and reason, and no other reason reports the wait. If that reason is `SubscriptionPending`, as after a restart or a new subscription, its message changes once the subscription has synced. It names the element and what fails, and the time at which the agent writes `Unhealthy` unless health holds again. If health holds again first, the hold-down ends and nothing is written, so a neighbor reset of a few seconds does not fail a domain. A change in what fails, such as a second peer going down, does not restart it. Health still comes only from `ON_CHANGE` events: the timer only decides when a failure that is still there is reported.

A lost session or subscription ends the hold-down, and `NoSession`, `SubscriptionFailed` or `SubscriptionPending` applies. The next subscription judges again and starts a full hold-down of its own once it has synced. So does an agent that restarts: it neither loses a failure that is still there nor reports it early, and a failure that began before the restart is reported a full hold-down after the new agent first sees it. Once `Unhealthy` is written, a change in what fails is written at once, and `Ready` turns `True` as soon as health holds, unless the member flapped. The stabilization window has no hold-down: a failure inside it is `HealthCheckFailed` at once.

**Flapping.** A failure shorter than the hold-down is never reported by the hold-down, so a session that resets every minute, down for 15 seconds each time, would never fail its domain. The agent therefore counts failure starts. A failure start is a failing verdict on a live subscription whose previous verdict on a live subscription, this one or one before it, was healthy. A change in what fails is no new start. Nor is the first verdict after the agent starts, which follows none. Across a lost session or subscription, a member that was healthy before the loss and fails on the next subscription counts a start, and one that failed before and after the loss does not. When the flap count of starts (3 by default) falls within the flap window (10 minutes by default), less than a window apart, the agent writes `Unhealthy` at once, without waiting for the hold-down. Its message says the member flapped, and names the element, what fails, the count and the window. One short failure, or two within the window, gives no `Unhealthy`.

After an `Unhealthy` for flapping, `Ready` turns `True` only once health has held without a break for the flap window, on the agent's clock. While health holds, `Ready` stays `Unhealthy`, and its message says that health holds and when `Ready` turns `True`. Otherwise a flapping member would turn `True` on every recovery. A failure before then is written at once and starts that wait again. A change in what fails is written at once, as after any `Unhealthy`.

The agent keeps the starts in memory and drops the ones older than the window as new verdicts arrive; no timer polls them. A lost session or subscription is no failure start and clears neither the starts nor an `Unhealthy` for flapping, but it ends a running hold-down and a running wait: the next subscription waits the full flap window again once it has synced and health holds. An agent that restarts loses the starts and any `Unhealthy` for flapping, and counts afresh. A member that flapped twice before a restart and once after it is therefore not reported. That errs toward not reporting, and every agent counts the same way. A flap window ends with every start in it once health has held for it, so a member that turned `True` after flapping starts counting afresh too.

The watch covers only an epoch that the journal records as `Committed` under the bound deployment UID and that is still the active epoch. A new epoch, the deployment's deletion, a rebind and the loss of leadership end it. Only an agent with an `Applier` runs it.

### Recovering an epoch

An epoch at `Applied` or `ApplyFailed` that no worker of the agent holds goes to recovery, on a worker of its own on the leader. An epoch journaled `notSent` skips the steps below: the element never held it, so recovery sends and reads nothing and records `Recovered` at once, with `notSent` kept. That holds whatever its recovery target, even an eligible one the element differs from. The rollout manager reads it as it reads a refused one (see [Running a release](#running-a-release)), and the comparison with the committed revision still reports any drift. That covers an epoch whose window failed, one whose `Set` failed, one that ended before its `Set` and was never sent (step 2 of [Applying an epoch](#applying-an-epoch)), one left `Accepted` by an agent that stopped (journaled `ApplyFailed` first), and one left `Applied` by an agent that stopped mid-window. A new leader picks each one up when it first reconciles the deployment, and so does an agent whose rebind waits for the epoch.

An agent journals an `Accepted` epoch with no worker of its own as `ApplyFailed` only once no other agent can still be reading its peers or sending its `Set`. That is at once for an epoch that was `Accepted` when the agent first read the journal, because an agent stops once it loses the lease, and for one the agent accepted itself. An epoch another agent accepted after that first read, during a change of leader, waits until its recorded time plus twice its apply timeout (one bounds the read of the peers already `ESTABLISHED`, step 2 of [Applying an epoch](#applying-an-epoch), and one the `Set`), the 15-second lease duration and one second for the recorded time's precision have passed: by then that agent has moved it on or stopped. Once the deployment has moved past the epoch, the longest apply timeout the settings allow counts. The agent queues the deployment again at that deadline, which is its only timer here. Recovery runs whatever the deployment's source and pause are, and it never looks at `Ready`, because a lost session clears it.

1. **The target.** The epoch's journaled recovery target is read from the API server and checked by the rule commit-confirmed uses (see [Applying an epoch](#applying-an-epoch)). The revoked prefixes are the epoch's own journaled list and the list the deployment's spec holds now, read live. An epoch journaled before the field existed has an empty list, so only the current list counts for it. Once the deployment has moved past the epoch, or was recreated, only the journal holds the promotion: the target must then be named after its own digest. No eligible target means nothing is sent, not even a cancel, and the epoch ends `Degraded` with reason `NoEligibleRecovery`. A return under the same release names no recovery target, so a failed return ends this way.
2. **A session.** The agent waits for a verified session, and runs the out-of-band check on it again before it sends anything. While that check fails, recovery retries with backoff and records one `Warning` event, `RecoveryWaiting`, on the deployment. The conditions keep saying why the epoch failed. The session reaches whatever element has the name now. If the element's UID is not the one the journal records, it was replaced, and nothing is sent: the epoch ends `Degraded` with reason `NoEligibleRecovery`, and the detail names both UIDs.
3. **Cancel.** Where the platform declares commit-confirmed, the agent sends the extension's cancel for `comet-<bound deployment UID>-<epoch>`, which restores the config the element ran before. Only an answer of `FAILED_PRECONDITION` or `NOT_FOUND` shows that the element holds no such commit, because it was never sent or the element rolled it back at its deadline. The agent then carries on. Any other answer, or none, leaves the commit possibly pending, so the agent sends the cancel again with backoff and sends nothing else until the rollback deadline has passed. The deadline is the epoch's rollback duration after its stage was recorded, or the longest the settings allow once the deployment has moved past the epoch. After it, a read decides.
4. **Compare, then `Set`.** The agent reads the owned paths and renders the target with `render.Render` for the interfaces the element has now. That rendering is what deletes a logical interface the failed revision added and returns a port it configured to the unused-port config. If the element differs, the agent sends the target in one `Set`, without the extension, bounded by the epoch's apply timeout. An epoch an agent left `Accepted` may never have been sent. The element is then as it was: if that is the target, the read matches, and nothing but a cancel, where step 3 sends one, has gone out. It never sends the failed revision again, and it sends the target at most once. Once the target is sent, the agent does not check its eligibility again, because the element holds it anyway: a read decides, and an outcome whose target has since become ineligible says why.
5. **Verify.** A read that matches the target journals `Recovered`. A read that still differs after the `Set` journals `Degraded` with reason `RecoveryUnverified`, and the detail says so when the element refused the `Set`. If the `Set` got no answer, the element may still be applying it, so the agent reads again with backoff for one apply timeout before it journals that. A `Set` the element refused is not waited for. A target that can no longer be rendered for the element also journals `Degraded` with that reason. The reason is the first phrase of the epoch's detail, so it reads the same after a restart.

The `applied` fields still come only from the commit under the bound UID, so after `Recovered` they name the last commit, which is the recovery target the promotion named. `Degraded` is `True` while the journal's newest epoch is `Degraded`, or while the element differs from its committed revision (see [State and recovery](#state-and-recovery)), and absent otherwise.

Two agents can both recover an epoch only across a change of leader. Each compares before it sends and sends only the target, and the journal's locked update records one outcome.

### Running a release

The rollout manager reads everything it decides on from the API server, not from its cache, and writes each promotion on the condition that the deployment has not changed since. It reads the authorization right before it promotes. A `ReleaseAuthorization` moves through `Pending`, `Started`, `Unknown`, `Completed`, `Failed` and `Cancelled`, and its `Progressing` condition says what it waits for or why it ended.

- **One active controller.** The condition on a write covers one deployment, so two controllers could each promote a different one. Only the leader runs releases, with one worker, and `comet-controller` refuses to start without `--leader-elect`.
- **Starting.** A `Release` starts when no other started `Release` and no `EmergencyWithdrawal` is outstanding, and no `Release` with a lower sequence is pending. It is cancelled if its `startDeadline` passes first, or if an authorization with the same or a higher sequence has already started.
- **Sequences outlive authorizations.** Each promotion under a `Release` or an `EmergencyWithdrawal` raises the deployment's `releaseSequence` to its own sequence if that is higher. The schema lets it rise only in a write that raises `activationEpoch`, and never fall. A `Release` cannot promote a deployment whose `releaseSequence` is at or above its own sequence, unless it made that deployment's last promotion, which lets it return a member. Such a release is cancelled before it starts, with a message that names both sequences, and fails if it has started. So the order holds at every deployment that a newer release or withdrawal has promoted, even after that authorization is deleted. While the newer authorization exists, the installation-wide cancel above still applies. Deleted authorizations can be pruned: an old manifest applied again cannot put old config back. A recreated deployment starts without a sequence, and an old release cannot use that, because its targets name the old deployment's UID. Neither an `EmergencyWithdrawal` nor a `DriftRestore` is checked.
- **Checking the targets.** All targets are checked before the release starts, and each again before its promotion. The deployment must have the UID the target names, be on `Managed`, and be neither paused nor retired. Its element must be `Active`. The revision must exist, be for that element, and have the digest the target names. It must originate no prefix that stays revoked once the release has lifted the ones it restores, and match the `inputManifest` if there is one. A target that fails a check cancels a release that has not started and fails one that has. The deployment is not touched.
- **One deployment at a time.** Targets are promoted in name order, each only after the one before has committed. A target whose revision is already committed is done, unless it asks to `reactivate` or `retire`, or the release restores prefixes. A `Release` promotes them by failure domain, as [Failure domains](#failure-domains-one-at-a-time-all-or-nothing) says.
- **Naming failure domains.** A `Release` names in `spec.failureDomains` the failure domain of each target whose staged change is at or above its rollout policy's `explicitFailureDomainsFrom` class (default `Disruptive`), and of each target with a `Disruptive` change whose platform has no commit-confirmed (see [Losing the element mid-activation](#losing-the-element-mid-activation)). A name covers the domain of that name at every site. The check runs on the staged result for the target's revision: when the release starts, which cancels it with reason `FailureDomainNotNamed` and names the domain, and again before a domain starts and before each promotion, which fails it, because the agent may stage a target only after the release started. An `EmergencyWithdrawal`, a domain's return to its previous revisions and a [repair](#repairs) name nothing: a repair only takes a member to a revision it has committed, or, after a failed withdrawal, to one that only drops the withdrawn prefixes. One function holds the order of the change classes, from `NoChange` to `Disruptive`, for this check and for staging.
- **Staging.** A promotion waits until the agent has staged the target's revision for the deployment's current generation and reports `Staged=True` for it. The element can change after that. The agent then keeps `status.staged` and sets `Staged` to `Unknown` or `False`, and the release waits and shows that reason. The first promotion after a deployment moves to `Managed` must be staged as `NoChange`, because it has no recovery target. Any other class fails the target. Later promotions name the last committed revision as recovery target, unless the promotion retires the element, or that revision is the same, is gone, originates a revoked prefix or was made for replaced hardware.
- **Outcome.** The rollout manager reads the outcome of an epoch from `status.appliedEpoch` and `status.epochs`. An epoch also fails if the agent refuses it with reason `PromotionRefused` or `DigestMismatch`, and one the agent journals `Recovered` with `notSent` fails the same way: nothing reached the element, so it needs no repair. Every other reason can pass, so the target stays in progress. The first target that fails ends the release, and nothing more is promoted. In a failure domain of more than one member, the domain first returns the members that committed.
- **A silent agent.** If the agent of the deployment in progress has not reported within `heartbeatTimeoutSeconds`, the release is `Unknown` until it reports. Nothing is promoted meanwhile, and nothing is counted as failed. For an agent that has never written a heartbeat, the time counts from the start of the release, and the outcome of the epoch still moves the release on.
- **A stuck target.** A target the release has promoted can wait for the agent to accept its epoch for a reason that is not final, such as `EpochSpent`, `JournalMissing` or `RecoveryConflict`, or because the agent has reported no `Accepted` condition for the deployment's current generation (`NotReported`). The release records the deployment, the epoch and when it first saw the wait in `status.targetWait`, so the time survives a new leader, and keeps it while the reason changes. Once the wait passes `comet-controller`'s `--stuck-target-after` (default 10 minutes), the release sets `TargetStuck`, whose reason is the agent's and whose message names the deployment, and emits one `TargetStuck` event. Both, and the `comet_release_stuck_targets` gauge, clear when the epoch is accepted, commits, fails or is replaced, or the release ends. The only timer is a requeue at the deadline. A final refusal is no wait: it fails the target. While the agent is silent, the release keeps what it recorded. An agent without an `Applier`, which only tests build, reports `ActivationNotSupported` for every epoch, so on such an agent every release reports its first target stuck once the threshold passes.
- **After a failure.** A failed release holds back later releases, but not an `EmergencyWithdrawal` or a repair, until `recoveryVerified` is set. That happens once no target it promoted still needs a repair (see [Getting out of a failed release](#getting-out-of-a-failed-release)). It cannot be deleted before. A failed release or withdrawal records each member it left `Degraded` or in a `Split` domain in `status.leftBehind`, and that list is what a [repair](#repairs) takes back.

#### Emergency withdrawals

An `EmergencyWithdrawal` stops originating prefixes at its targets and may change nothing else. It is checked, staged and promoted like a `Release`, with these differences.

- **Beside a release.** It starts while a `Release` is outstanding, whatever their sequences, and also when that release has failed. A second `EmergencyWithdrawal` waits while the first is `Started` or `Unknown`, and pending ones start in sequence order. It does not wait for one that failed, whatever its recovery, so a new withdrawal can reach the elements a failed one never promoted. Its own sequence cancels nothing already started, but later releases must exceed it, and its targets record it in `releaseSequence`.
- **It goes first.** It promotes nothing while any deployment is still activating. The release beside it finishes the failure domain it is in, returns included, then promotes nothing until every withdrawal is over, and until recovery is verified for each one that failed. A withdrawal promotes nothing in a domain that a `Release` has in progress until that domain finishes, because the domain would no longer change all or nothing.
- **Not all or nothing.** Failure domains order a withdrawal's targets no differently from a single target, and a failed one is not returned. A withdrawal's promotion carries no recovery target, so its members could not be returned, and withdrawing a prefix from one member is the point.
- **A silent agent holds it up only in its own domain.** The deployment a withdrawal waits for can be at another site whose agent is down. Once that agent has not reported within `heartbeatTimeoutSeconds`, the withdrawal stops waiting for it at a target in another failure domain, so one dead agent does not hold up a withdrawal elsewhere. An agent that has never reported is not taken to be silent. At a target in the same domain the withdrawal keeps the reason `WaitingForActivation`, and its message names that deployment. Bring that agent back. If it is gone for good, an admin deletes that deployment as the controller, with the command under **Emergency changes** in [Admission](#admission).
- **Shared targets.** While both want a deployment, the withdrawal's revision is its candidate. An epoch already in flight keeps its own revision as the candidate until its outcome is recorded. Once a deployment has committed the withdrawal's revision, the release leaves that target alone and can still complete. Its `Progressing` message names such targets. If the withdrawal failed there, the release takes the target up again, and fails if its own revision originates the revoked prefix. The withdrawal's higher sequence does not stop it while the withdrawal exists. Do not delete a withdrawal before the release beside it is over. The release would then take its target up again if the withdrawal committed there, and if it did not, the release fails at that target with reason `Superseded`, because it can no longer tell that a later withdrawal raised the target's `releaseSequence`.
- **Only a withdrawal.** The target's revision is compared with the last one committed since the deployment moved to `Managed`. Without the withdrawn prefixes, both must hold the same objects with the same specs, and the new one must originate none of those prefixes. Both must also name the same platform and semantics version, since another one can render everything differently. A change to an interface is refused, and so is a target whose hardware was replaced since that commit, whose element is `Degraded`, or that has nothing committed. If a `Release` promotes a target at an epoch above the one `status.startEpochs` recorded when the withdrawal started, forward or in a failure domain's return, and the target is then refused as `NotOnlyWithdrawal`, the withdrawal leaves that target untouched. Its `Overtaken` condition names the target and says to cut a new withdrawal from the revision committed there now. It goes on with its other targets, then ends `Failed` with reason `NotOnlyWithdrawal`, so the target left behind shows. A target refused as `NotOnlyWithdrawal` that no `Release` has promoted since the withdrawal started, such as one whose epoch was in flight then and has committed since, fails the withdrawal there and ends it. An element whose intent holds changes that are not committed there needs the steps under [Unreleased changes](#unreleased-changes).
- **The prefixes stay revoked.** The promotion adds the withdrawn prefixes to the deployment's `revokedPrefixes`, even if its committed revision no longer originates them. No later release or recovery can originate them there until a reviewed `Release` lifts them (see [Announcing a prefix again](#announcing-a-prefix-again)). A deployment holds 64, and a target that would exceed that is refused, so a withdrawal names 64 at most. A recreated deployment starts without them, so take the prefix out of the element's intent before it goes back to `Managed`.
- **If it fails.** The committed revision originates the prefix, so the promotion names no recovery target, and a failed target ends `Degraded`. Only two things can then set `recoveryVerified`: a [repair](#repairs), or a return to `Baseline` as described below. A return to `Baseline` can announce the prefix again: see the warning there. A repair cannot: its target must only withdraw the prefixes, checked as for the withdrawal itself, so it is the one repair whose revision the member need not have committed before. The elements the failed withdrawal never promoted still originate the prefix, and a new withdrawal for them does not wait for the failed one.

##### Unreleased changes

comet builds a revision only from the element's current intent, and a withdrawal's revision must match the committed one apart from the prefixes. While a release is under way, an element it has not reached yet still has the old revision committed, but its intent already holds the release's changes. A revision built from that intent with the prefix taken out is refused as `NotOnlyWithdrawal`, and the message names an object that differs. The operator reverts the unreleased changes for that element before the withdrawal's revision is built:

1. Put the element's intent back to what is committed there, without the withdrawn prefixes. The controller builds the committed revision without the prefixes from it.
2. Cut an `EmergencyWithdrawal` to that revision, with a sequence above every other authorization's. The withdrawal makes that revision the deployment's candidate, and the agent stages it.
3. Once the agent has staged it, the unreleased changes can go back into the intent, still without the prefixes. The withdrawal keeps its revision as the candidate until it is over.
4. The release under way leaves the element to the withdrawal and completes without its change there. Its `Progressing` message names the element. A later release brings the change to that element.

The withdrawal's revision is always one the controller built from intent. Reverting the intent is what lets the revision differ from the committed one only by the prefixes.

##### Announcing a prefix again

Only a `Release` lifts a revoked prefix, by naming it in `restoredPrefixes`. The promotion removes it from the deployment's `revokedPrefixes`, and its record from `revocations`, in the write that raises `activationEpoch`, so the agent never sees the prefix lifted without the epoch that comes with it. The schema refuses any other write that removes a revoked prefix.

- **Whole entries only.** Each restored prefix must be an entry of every target deployment's `revokedPrefixes`. A prefix inside an entry, or one the deployment has not revoked, fails the target with reason `PrefixNotRevoked`, and the message names the prefix and the deployment. A release whose targets revoked different prefixes is split into one release per set. The check runs before the release starts and not again: while it runs no other `Release` can lift an entry and a withdrawal only adds them, so a target that no longer lists the prefix had it lifted by this release. A target that another authorization promoted since, and that the release takes up again, therefore passes.
- **What stays revoked still counts.** The target's revision is checked against the prefixes that remain, so an entry the release does not restore, or a broader entry around the restored one, still refuses it. The recovery target is chosen against the same list.
- **A new epoch even on the committed revision.** A target of a release that restores prefixes is promoted even if its revision is already committed, so a release can lift a prefix without changing the element's configuration.
- **A newer withdrawal wins.** Lifting a prefix that a newer withdrawal revoked would undo that withdrawal, so the target fails with reason `PrefixWithdrawnSince` in either of two cases. Cut a new release to restore it.
  - An `EmergencyWithdrawal` that started after the release, or in the same second, withdraws a restored prefix at the target's deployment, whether or not it reached the deployment. Start times are kept to the second, and a release starts only while no withdrawal is outstanding, so a withdrawal with the same start time started after it.
  - The deployment revoked the prefix at a later epoch than it had when the release started. Each promotion records, in `recovery.revocations`, the epoch at which it revoked each prefix: a withdrawn prefix gets the new epoch, even if it was revoked before, and every other entry keeps its record. The release records each target's epoch in `status.startEpochs` when it starts. This holds after the withdrawal is deleted, which a finished withdrawal can be. A target whose start epoch or revocation record is missing is refused as well.
- **A target left to a withdrawal keeps its entries.** A target that the release leaves to a withdrawal that committed there (see **Shared targets**) is not promoted, so the release lifts nothing at it. Its `Progressing` message names such targets. Cut a new release for them.
- **Retrying.** A release that fails after lifting the prefix at some targets leaves it lifted there. A new release that restores it names only the targets that still revoke it, because the others would fail `PrefixNotRevoked`.
- **Later releases.** Once the prefix is lifted, a later release that originates it needs no `restoredPrefixes`.

To announce a withdrawn prefix again, put it back in the element's intent, and cut a `Release` to the revision the controller builds, with the prefix in `restoredPrefixes`. To free room for a new withdrawal at a deployment that holds 64 revoked prefixes, cut a `Release` to the revision it has committed, restoring an entry its elements no longer originate. The element's configuration does not change, and the entry is gone once the epoch is promoted.

#### Getting out of a failed release

`status.epochs` and the `Accepted` condition of the deployment that failed show which case applies. Each one lets the next release start, and none retries the failed one: fix the cause and cut a new release with a higher sequence. Cases 3 and 5 can instead be cleared by a [repair](#repairs), which keeps the element on `Managed`.

1. **The element is back on its recovery target.** The agent reports the epoch as `Recovered` and `status.appliedRevision` names the recovery target. The rollout manager then sets `recoveryVerified`. Nothing else is needed.
2. **The agent refused the epoch.** `Accepted` is `False` with reason `PromotionRefused` or `DigestMismatch`. Nothing was applied, so `recoveryVerified` is set with the failure. The same holds for a target that failed a check before its promotion.
3. **The element is `Degraded`.** It has no recovery target, or could not be restored to it. Set the `Enrollment` to `source: Baseline` with a `sourceHandoff` that names the baseline tag (see [Enrolling an element](#enrolling-an-element)), and load that baseline on the element. The target stops counting once the agent reports in `status.effectiveSource` that the element left `Managed`. The element returns through `Shadow` and a `NoChange` diff, and its first promotion must be `NoChange` too. **Warning:** loading the baseline replaces the element's owned config, and `revokedPrefixes` applies only while the deployment is on `Managed`. If the baseline originates a prefix that a withdrawal revoked, the element announces it again. Take that prefix out of the baseline before you load it, and out of the element's intent before it returns to `Managed`.
4. **The deployment is gone or was recreated.** The target no longer counts, because the release names the old deployment's UID. The agent accepts a recreated deployment only once the `Enrollment`'s `rebind` names the old UID. Do not delete a deployment just to clear a release. The element keeps whatever the failed epoch left on it, and returning it to `Baseline` does the same without losing the journal's binding.
5. **A failure domain is `Split`.** `status.leftBehind` names each member left on another revision than the rest. Cut a repair that takes each back to the revision it names, or deal with the member as [Repairs](#repairs) says when it names none.

#### Repairs

A repair is a `Release` with `spec.repair` set. It takes members that failed authorizations left behind, or that a [drift restore](#drift) left `Degraded`, back to config they have already run, and needs no `Baseline` round trip. The schema refuses `repair` on any other type, and on a release that restores prefixes or retires an element. A repair starts past failed releases and withdrawals and past pending ordinary releases, which it then cancels if their sequence is lower, but waits for any started release and any running withdrawal.

- **What it may target.** A repair names every member of each domain it touches, as any release does. A target whose committed revision is its target, with no `reactivate`, is unchanged; its epoch may have been refused or recovered under the failed release. Every other target must be a member in the `status.leftBehind` of a failed authorization that is outstanding, under the same deployment UID, or a member whose last epoch a `DriftRestore` promoted and left `Degraded` (see **A restore that fails** in [Drift](#drift)). Otherwise the repair is cancelled with reason `NotLeftBehind`. So it changes no healthy member.
  - A `Degraded` member is taken back to its committed revision, with `reactivate`, for a new epoch of it (`RepairMismatch` otherwise). After a failed withdrawal, its target may instead be a revision that only withdraws the prefixes from the committed one, checked as **Only a withdrawal** says (`NotOnlyWithdrawal`, `RevokedPrefix`).
  - A member a `Split` left behind is taken to the revision its entry names, its previous revision, which the rest of its domain runs (`RepairMismatch` otherwise). An entry with no revision, because the member's deployment was recreated or left `Managed` before its return, cannot be repaired (`NotRepairable`).
  - Either way the revision must be one the deployment committed under its current UID and above `managedFromEpoch`, as its `ActivationJournal` shows (`NotCommitted` otherwise). The journal keeps the last 64 epochs and the `committed` entry, so a revision committed further back no longer counts: hand such a member back through `Baseline`.
  - A `Split` repair revokes again the prefixes the failed release restored, as the domain's return would have.
- **Readiness.** A repair waits, with reason `WaitingForDomain`, while a member it changes is not `Reachable`, has no verified identity, or is not managed out of band, and its message names the member and the condition. It starts nothing until all three hold. A paused member cancels it with reason `DeploymentPaused`. A member it leaves unchanged need not be healthy, so a repair can start on a domain that is not.
- **Running.** Its members activate one at a time, in name order, under the same health checks, and count against `maxUnavailable` as any domain does. With more than one of its domains in progress, a member that fails stops every one of them: each is `Stopped`, nothing in them is returned, and the repair fails. A member it does not promote does not fail it by going unhealthy.
- **If it fails.** The domain is `Stopped` at the member that failed, the repair ends `Failed` with its `RepairFailed` condition naming the member, and nothing more is promoted, returned or retried. The member stays in the failed authorization's `status.leftBehind`. The agent's recovery may leave it on the revision it had committed before the repair, which for a `Split` member is not the one the rest of its domain runs, so the domain is still split. Cut another repair, or deal with the member as below.
- **Clearing the failed release.** Each failed authorization re-checks its entries whenever its deployments change. A `Degraded` entry is dealt with once its member committed a later epoch under the same UID, its deployment was recreated, or it left `Managed`, as for any failed target. A `Split` entry is dealt with once its member committed the revision it names at a later epoch, once the deployment is back on `Managed` since the split (recreated on `Managed`, or its `managedFromEpoch` at or above the entry's epoch), or once its element is no longer `Active`. Leaving `Managed` alone is not enough, because the domain is still split. The last two are the way out for an entry that names no revision, which no repair can take back. When every entry is dealt with, the failed authorization gets `recoveryVerified`, and its `DomainSplit` condition turns `False` with reason `Repaired`. The domain's own record stays `Split`. A member that a drift restore left `Degraded` has no entry to clear: the standing authorization records nothing, and the member stops counting with the repair's promotion.

### Failure domains: one at a time, all or nothing

A failure domain is a set of elements that back each other up. A ToR pair is one domain. Its members are never changed together, and a release either lands on every member or on none. Giving each ToR its own domain would let a release finish on one member and leave the pair on different revisions.

- **Members.** A failure domain is identified by its site (`spec.site`) and its name, the element's resolved failure domain: `rack-1` at two sites is two domains. A domain's members are every `NetworkElement` at its site whose resolved failure domain it is and whose `lifecycle` is `Active`, enrolled or not. A `Decommissioning` or `Retired` element takes no new activation, so it is no member and does not hold its partners up; a release that targets it fails that target's checks. An `Active` member that is not enrolled has no deployment to target, so its domain cannot start: that is what keeps a pair all or nothing. Leave such a pair out of the release until both members are enrolled. The controller records them in `status.domains[].members` when it first sees the release, before it starts. A release names every member of a domain it changes, a member that does not change with its committed revision. A domain holds at most 32 members, and a release's domains 1024 in all, which keeps its status small.
- **Before it starts.** A domain starts only when every member has a staged revision the release authorizes, or has it committed already, is `Ready`, is healthy and is not paused. If one member cannot take the change, none does: the release waits with reason `WaitingForDomain`. A repair is the one exception (below).
- **Membership changes.** A domain whose members differ from the recorded ones does not start, nor does one with a member the release does not target or one that is too large. Each cancels a release that has not started, with reason `MembershipChanged`, `MemberNotTargeted` or `DomainTooLarge`, and fails one that has. A changed membership is accepted only through a new release, which records the members as they are then.
- **Repairs.** A release may start on a domain that is not all healthy only if it is a [repair](#repairs): it changes only members a failed authorization left `Degraded` or in a `Split` domain, or a drift restore left `Degraded`, each to a revision it has committed before, so it converges the domain. A member that fails a repair stops it, with the domain `Stopped`, and comet does not retry it.
- **One at a time.** Members activate in a fixed order, by name. The next member starts only after the one before it has applied, held its health for `stabilizationSeconds` and committed.
- **Watching the ones already done.** A member that has committed stays under its health checks until the whole domain finishes. If it goes unhealthy while a later member is activating, the domain fails. The agent reports this as `Ready=False` with reason `Unhealthy` for the deployment's current generation, only for a committed epoch past `stabilizationSeconds`, once the failure has held for the hold-down, or at once if the member flaps, as [Applying an epoch](#applying-an-epoch) says. A lost session or subscription, or drift, is not `Unhealthy`, and the domain waits. The controller records the failed member in `status.domains[].failedMember` the first time it sees the failure, so the domain still returns if the member is healthy again.
- **All or nothing.** If any member fails, that member recovers to its previous revision as usual. Then, once no epoch of the domain is in flight, every member that had already committed is returned to its previous revision, in reverse order, one at a time and under the same health checks. The release that authorized the change also authorizes this return. The previous revision is the recovery target of the member's committed epoch. A promotion carries the rendered digest the agent stages, and the agent stages only the candidate, so the controller makes the previous revision the member's candidate, waits until it is staged, and promotes it as a new epoch under the same release with the release's revision as recovery target. The agent accepts such a return only under that release and only to that recovery target. A member whose committed epoch had no recovery target, such as its first promotion on `Managed`, cannot be returned. Nor can one whose previous revision originates a prefix in the deployment's `revokedPrefixes`, because the agent does not check a return against them: the controller refuses that return as it refuses any promotion of such a revision. A return also undoes what the release did to revoked prefixes. Every prefix a release restores was revoked at each of its targets when it started, so a return revokes it again, recorded in `revocations` at the return's epoch. A member whose previous revision originates such a prefix cannot be returned, and the return of a member whose release revision originates one names no recovery target.
- **Other failures.** A release never ends with a domain in progress. If a target outside the domain fails meanwhile, the domain returns its committed members first, as for a member's failure, and then the release fails with that target's reason. A domain of one keeps what its member committed. A member that committed the revision of an emergency withdrawal that started after the release is not on the release's revision: in a domain of more than one it fails the domain, which then cannot be `Complete`, and a domain that has not started fails the release with reason `Superseded`. A domain of one leaves its member to the withdrawal, as **Shared targets** says.
- **Several domains in progress.** When `maxUnavailable` lets more than one domain run, a failure in any of them, or of a target outside them, makes every domain in progress return the members that committed, and no other domain starts. The release fails once none is in progress. Until then its `Failing` condition holds the first failure, with the reason the failed domain ends with, and the release ends with it whichever domain is over last, unless a domain is `Split`: the release then ends with reason `DomainSplit`. An epoch counts against the budget only while its authorization is not over. A member that fails in a domain returning for another's failure becomes that domain's failed member, so a `Degraded` one is left to a repair. A domain of one that another's failure stopped keeps what its member committed.
- **Upgrading.** A controller from before sites records domains without one. The controller gives each such entry the site of its first member that still exists, or `unknown`, before it writes the release.
- **Outcome.** `ReleaseAuthorization.status.domains[]` records each domain, with its name and site, as `Pending`, `InProgress`, `Complete`, `RolledBack`, `Split`, or, for a repair, `Stopped`. A domain is `Complete` only when every member has committed the new revision. It is `RolledBack` when every member that committed is back, and the release ends `Failed` with `recoveryVerified` unless the failed member is `Degraded`. It is `Split` when a return fails or cannot be made, or when a member's revision is no longer known: the failed member's deployment is gone or recreated, or it left `Managed`, and it may have committed the new revision. The release then ends `Failed` without `recoveryVerified`, and its `DomainSplit` condition names the domain for alerting, and `status.leftBehind` records each member a repair must take back. Either way no other domain starts. A `Split` release stays outstanding, and holds back later releases, until a [repair](#repairs) clears it.
- **The limit of "atomic".** Members change in sequence, so the domain runs mixed revisions while it is in progress. That is intended. And a return can itself fail. The domain is then `Split`, the release stops for every remaining domain, an alert fires, and a person decides. comet does not retry a failed return on its own.
- **Retiring a member.** Only a `Release` may set `retire` on a target; the schema refuses it on an `EmergencyWithdrawal`, which changes nothing but the prefixes it withdraws. A retired member has no recovery target and no later release promotes it, so a domain whose member retires has nothing to return that member to. If another member fails after the retire commits, the domain ends `Split`. Retire a domain's members only when that outcome is acceptable.
- **Between domains.** `RolloutPolicy.maxUnavailable`, default 1, is how many domains may be in progress at one site. A pending domain starts only while fewer than its own policy's `maxUnavailable` domains at its site are in progress, so a release whose domains name different policies is governed domain by domain. Domains count under any authorization: those a running `Release` has `InProgress`, and those with a member whose epoch is in flight under any other authorization. An `EmergencyWithdrawal` promotes one target at a time and returns none, so it holds a domain only while that target's epoch is in flight. It counts against the budget but is never held back by it, because it goes first. A [drift restore](#drift) in flight counts too, and waits for room like a release's domain. Pending domains start in name order at each site. One that waits for room holds up the later ones at its site, and one whose members cannot take the change yet holds up none. Members of different domains activate at the same time; within a domain they still go one at a time.
- **One policy per domain.** Each `Enrollment` names its element's `RolloutPolicy`, but `maxUnavailable` and the health settings act per site and per failure domain. Every enrolled element in a failure domain must therefore name the same policy. If they differ, the controller sets `Ready=False` with reason `PolicyConflict` on the domain's `Enrollment`s, and the rollout manager does not start that domain. This spans objects, so the controller enforces it, not the schema.

An element with no partner is a domain of one, and behaves as before: its failure fails the release with reason `TargetFailed`. An element is `Ready` only with a resolved failure domain, so every enrolled element has one; a target whose element has none runs after every named domain, in name order, and gets no `status.domains` entry. Domains run in name order, one at a time at each site unless `maxUnavailable` allows more.

### Losing the element mid-activation

gNMI requires all operations in a `SetRequest` to apply as one transaction, so a dropped connection should leave the old config or the new one, never a partial one. A change that cuts the agent off from the element is the real danger, because the agent then cannot recover it. There are two defenses:

1. Management is out of band and never owned. The agent reaches the element through a management interface and VRF under `neverOwnedPaths`, and verifies that before enrollment and before every activation (see [Baseline prerequisites](#ownership-of-element-config)). Owned static routes, VLANs and BGP are all in the default network instance, so no change to them touches the agent's path.
2. Where `Platform.commitConfirmed` is true, the agent sends the `Set` with the gNMI commit-confirmed extension and a rollback duration a little longer than `stabilizationSeconds`, and confirms only after health holds. The element reverts on its own if the agent goes silent.

Where commit-confirmed is not available, the deployment records `RequiresAgentRecovery`, and a release containing a `Disruptive` change must name each failure domain explicitly (see **Naming failure domains** in [Running a release](#running-a-release)). `explicitFailureDomainsFrom` is at most `Disruptive`, so this rule names no domain that the policy does not already; it holds whatever the policy says. That is the default, and `Platform.commitConfirmed` is false unless a platform's lab suite proves the extension works. Support for it is not documented for the platforms in scope, and OpenConfig's public test suite has no test for it, so the design assumes it is absent. A NETCONF fallback for the commit step is not part of the design.

## Enrolling an element

1. **Baseline.** An element running its baseline config has a `NetworkElement`, an `Enrollment` and a deployment with `source: Baseline`. The agent only reads: it verifies identity and out-of-band management, records capabilities and subscribes to owned paths.
2. **Import.** `comet element import <element>` reads the owned paths with gNMI `Get` and writes the typed resources. Any leaf the platform's conformance matrix does not cover is refused by name, so nothing is lost silently.
3. **Shadow.** The controller resolves a revision from the imported resources. The agent stages it and reports the diff while applying nothing. Enrollment requires a `NoChange` diff.
4. **Managed.** The first release promotes that `NoChange` revision, which leaves the element unchanged and gives the journal its first committed epoch and a recovery target. Only after that are real changes promoted.

**Import keeps everything under an owned path.** Every definition found there becomes its own object, whether or not anything references it: a policy, prefix set or peer group that no neighbor uses is imported too. The same holds for interfaces: every logical interface, and every physical port whose config differs from the unused-port config, becomes an `Interface`. Without that, the first `replace` would delete or reset it and the first promotion could not be `NoChange`. The operator removes unused definitions afterwards, as ordinary reviewed changes.

The way back is to set `source: Baseline` with a `sourceHandoff` naming the baseline tag. The agent stops writing, and the baseline becomes the source again the next time it is loaded.

**Who enrolls an element.** The operator's intent and the rollout manager's promotions live on separate objects, so each object keeps one `managed-by` writer:

- **`Enrollment`**, one per element and named after it, is written by the deployment repo. Its spec holds `source`, `sourceHandoff`, `paused`, `rebind` and `rolloutPolicyRef`. The controller writes its status. Every enrolled element in one failure domain must name the same `rolloutPolicyRef`, or the domain reports `PolicyConflict` and does not start (see [Failure domains](#failure-domains-one-at-a-time-all-or-nothing)).
- **`ConfigDeployment`** has one spec writer, the controller. It creates the deployment only when an `Enrollment` exists, copies `source`, `sourceHandoff`, `paused` and `rebind` into it, and writes every promotion field itself. The agent writes its status.
- **The candidate.** While the deployment is on `Shadow` or `Managed`, the controller sets `candidateRevisionRef` to the element's `currentRevisionRef`, by the rules under [Resolving intent](#resolving-intent). While the intent does not resolve, for example because the element is not ready, the deployment keeps the candidate it has. While a started release has not finished with the deployment, the candidate is the revision the release names, even if the intent has moved on. A deployment on `Baseline` has no candidate, and one that returns to `Baseline` loses it.
- **Moving to `Managed`.** The controller moves the deployment from `Shadow` to `Managed` only once the agent has staged the deployment's current candidate as `NoChange`, for the deployment's current generation, and reports `Staged=True` for that generation. Until then the `Enrollment` reports `Accepted=False` with reason `AwaitingNoChange` and gives the agent's reason if there is one, and its other fields are still copied. An earlier `NoChange` does not count, even for the same revision, because the element can have changed since. While the `Enrollment` sets `paused`, the deployment stays on `Shadow`, even if its result is current and it is not paused yet, because the agent stages nothing for a paused deployment. The schemas of both kinds refuse a jump from `Baseline` to `Managed`, and a move out of `Managed` to anything but `Baseline` with `sourceHandoff`. If the `Enrollment` is already on `Managed` and the deployment is on `Baseline` or does not exist, the deployment goes through `Shadow` first.
- **Commits from before.** In the write that moves a deployment to `Managed`, the controller sets `managedFromEpoch` to the current activation epoch. The schema allows no other change to the field. The baseline can have changed the element since any epoch up to that one, so such a commit is not used as a recovery target, and its revision does not count as committed.
- **Deleting an `Enrollment`** pauses the deployment. The controller never deletes a deployment, since the agent's journal is bound to its UID.
- **Recreating an `Enrollment`.** A new `Enrollment` starts on `Baseline` or `Shadow`. If the deployment cannot move to that source, for example because it is `Managed`, the controller pauses it and reports `Accepted=False` with reason `SourceConflict` until the `Enrollment` reaches the deployment's source through the usual steps, or is on `Baseline` with `sourceHandoff`. The deployment then takes the `Enrollment`'s own `paused` value again.
- **A missing element.** If no `NetworkElement` has the `Enrollment`'s name, the controller creates nothing, pauses the deployment if there is one, and reports `Accepted=False` with reason `ElementNotFound`.
- **A recreated element.** A deployment names its element by UID, and that reference is immutable. If the element was deleted and created again under the same name, the controller pauses the old deployment, gives it no new candidate, and reports `Accepted=False` with reason `ElementRecreated`. `status.deploymentRef` still names the old deployment. To continue, an admin deletes that deployment as the controller, with the command under **Emergency changes** in [Admission](#admission), and the controller creates a new one. The agent accepts it once the `Enrollment`'s `rebind` names the old UID.

Every enrollment step and every pause is therefore a reviewed change in the deployment repo, like a release. None of them pushes config on its own: `Managed` only allows a release to promote, and `Baseline` and `paused` stop writes. A pause takes effect after Flux applies it, so an operator commits it before starting hands-on work.

## State and recovery

- **The API** holds intent, revisions, deployments and release state. The controller is stateless and rebuilds everything from watches.
- **The agent's journal** is one `ActivationJournal` object per element, bound to the deployment UID and the cluster ID. It records accepted, applied, committed and recovered epochs, so a restarted or failed-over agent never re-applies a spent epoch and can finish a pending recovery.
- **A rebind resets the journal's epochs.** Epochs count per deployment UID. When a recreated deployment's `spec.rebind` names the old UID, the agent binds the journal to the new UID, resets its high-water mark and drops its epoch entries in one write. The new deployment starts at epoch zero, and its first promotion is epoch one. The journal's schema allows the high-water mark to fall only in a write that changes the bound UID.
- **A rebind carries the committed entry over, and nothing compares with it.** The `committed` entry records the deployment UID it was committed under. The rebind carries it over unchanged, as a record of what the element last committed. The high-water rule applies to it only while its UID is the bound one, and the schema refuses a new or changed entry under any other UID. The first commit under the new deployment replaces it. Until then the agent reports no commit in the new deployment's `status.applied*` fields. Adoption, the comparison of a reloaded baseline and drift compare only with a commit under the bound UID above `spec.managedFromEpoch`, so a carried commit is never compared with. So a release treats the deployment as one with nothing committed: its first promotion must be `NoChange` and names no recovery target, and an `EmergencyWithdrawal` refuses it.
- **A pending epoch is finished before the rebind.** If the last epoch was still `Accepted`, `Applied` or `ApplyFailed`, the agent first completes its recovery from the journal and records `Recovered` or `Degraded` under the old UID, with the commit ID of the old UID. The schema refuses a rebind until then, so a recovery target is never lost.
- **A refusal is journaled.** `spec.refused` holds the last epoch refused for good, its reason and detail, written with `highWater` at that epoch, so the agent reports the same refusal after a restart. An epoch at or below `highWater` with no entry and no record was spent elsewhere, and is not reported as refused.
- **Each epoch keeps its own revoked prefixes.** A journal entry records the `revokedPrefixes` of the promotion it ran under. A later promotion can name fewer, because a reviewed release may drop one. Recovering an epoch restores no revision that originates a prefix in the entry's list or in the deployment's current list.
- **Who guards against replay after a rebind.** The schema does not tie a change of the bound UID to an actual `spec.rebind`. `ReleaseTarget.deploymentUID` pins each authorization to one deployment UID, and the rollout manager, before it promotes, and the agent, before it applies or rebinds, own that check.
- **One writer per epoch.** The agent writes the `Accepted` stage with an optimistic-concurrency update before it sends a `Set`, so two agent replicas can never both act on one epoch.
- **Why the journal is in the API.** Fabric-router keeps its journal on the node's disk because FRR must restore its config at boot without the API. A network element keeps its own committed config across reboots, so the agent has no offline-boot duty. The cost is that the agent cannot start an activation while the API is down, which loses nothing, since promotions come from the API.
- **A lost journal.** The agent adopts a promoted deployment whose journal is gone from its `status.applied*` fields, which come only from a commit under its own UID. It writes a new journal with the high-water mark at `spec.activationEpoch`, so no spent epoch runs again: the active epoch then reads as `EpochSpent` until the next promotion.
  - A commit above `spec.managedFromEpoch` is compared with. The agent reads the element's owned paths and renders that revision for the element as it is. An element that matches is adopted with that committed entry. One that differs gets the entry too, and is `Degraded` with reason `CommittedMismatch` until a release reactivates the committed revision, the same contract as fabric's `Reactivate`, or a drift comparison finds the element on it again (see [Drift](#drift)). The deployment stays `JournalMissing` while the agent cannot compare yet.
  - A commit at or below `spec.managedFromEpoch` is ignored, and so is one a rebind carried over. Status never reports a carried commit, so the agent takes a deployment with `spec.rebind` set and nothing committed under its own UID to have one. When it is the only one, the journal gets no committed entry, and the deployment is not `Degraded`.
  - A deployment promoted since it moved to `Managed` that has no commit at all is `Degraded` with reason `NothingCommitted`: nothing tells what the element runs. Status keeps the condition across a restart or a change of leader, because the journal still holds no commit to compare with. The first commit clears it.
  - An element whose UID is not the one the deployment names was replaced, and its deployment's status describes the old one. The agent writes no journal for it, and the deployment stays `JournalMissing`, with a message that names both UIDs. The comparison of a reloaded baseline likewise skips an element whose UID is not the journal's.
  - Off `Managed`, the agent compares nothing and writes the journal without a committed entry, since the next move to `Managed` ignores every earlier commit. A pending recovery is always finished, whatever the source.
- **A reloaded baseline.** Each time a session to the element is established while the deployment is on `Managed` and no epoch is pending, the agent compares the element with its committed revision as adoption does. An element that differs is `Degraded` with reason `CommittedMismatch`. This catches a baseline reloaded while the session was down. A change that arrives while the session is up is drift, which [Drift](#drift) reports, and a drift comparison that finds the element on its committed revision again clears the mismatch. The agent keeps the result in memory and compares again on its next session, or on the same one once an epoch has been recovered, because recovery changes the element. Until it has compared, a restarted agent leaves the condition as it is. A comparison that fails is retried with backoff and never holds up an epoch.
- **Elements** keep their last committed config when the agent or the cluster is down. Nothing on an element depends on comet staying up.

## Drift

The agent keeps an `ON_CHANGE` subscription to every owned path. If a change arrives that the agent did not make, it compares the element with the committed revision and sets `Drifted=True` with a redacted diff.

**Detecting drift.** Only an agent with an `Applier` compares, because only it commits.

- **What is compared.** The agent reads the owned paths and renders the committed revision for the interfaces the element has now, as recovery does (see [Recovering an epoch](#recovering-an-epoch)), so a logical interface that someone added shows as a line that removes it. The provider normalizes both sides. The committed revision is the journal's `committed` entry, and counts only under the bound deployment UID and above `spec.managedFromEpoch` (see [State and recovery](#state-and-recovery)).
- **When.** The agent compares when the subscription that staging keeps reports a change, when that subscription is in place again after it ended, and once when an epoch ends. It reads nothing on a timer. An element that keeps changing is compared less and less often, from 1 to 100 seconds apart, as for staging.
- **When not.** Nothing is compared while the deployment is off `Managed` or has no such commit, and the deployment then has no `Drifted` condition and no `status.drift`. Nothing is compared either while an epoch is `Accepted`, `Applied` or `ApplyFailed`, or a worker of the agent holds one: the agent's own `Set` arrives then, and the stabilization window fails on anyone else's change. `Drifted` keeps its value until the epoch ends. A pause does not stop the comparison.
- **Whose change it is.** A difference is drift when it follows a change on an owned path while the session is up.
  - A difference found when a session is established is `Degraded` with reason `CommittedMismatch`, not drift. The first drift comparison on a session comes after that one. It can clear `Drifted`, and sets it only if the session's own comparison matched, so the change came since. After a session's comparison that differed, the first drift comparison reads the element once more, in case it changed back before the subscription was in place. The next change on an owned path is compared and sets `Drifted`, and the report then holds every difference from the committed revision, the earlier ones too.
  - The comparison after an epoch that ended `Recovered` or `Degraded` can clear `Drifted` and never sets it, because the agent made that change. The one after a commit can set it, and so can the one after an epoch journaled `notSent`, for which the agent sent the element nothing.
  - A committed revision that no longer exists, has another digest or cannot be rendered for the element is not drift either. The session's comparison reports it as `Degraded`.
- **The report.** `Drifted` is `True` with reason `OutOfBandChange`, and `status.drift` holds the changed paths and the diff that [staging](#staging-a-candidate) would show for the committed revision: up to 512 paths and 64 KiB, with `diffTruncated` set when anything was cut. A value shows only for a leaf that the committed revision's request sets. `detectedAt` is the time of the first difference and stays until the drift clears, also when the paths change. A comparison that finds the same report writes nothing.
- **Clearing.** Once the element matches, `Drifted` is `False` with reason `MatchesCommitted` and `status.drift` is removed. Both are removed when the deployment leaves `Managed`.
- **Drift left in place across a new session.** A reboot of the element, a session that drops or an agent that fails over starts a new session, and its comparison finds the change still there. The deployment is then `Degraded` with reason `CommittedMismatch` as well, and `Drifted` and `status.drift` stay as they were. A `Degraded` member is not healthy, so no release starts in its failure domain (see [Failure domains](#failure-domains-one-at-a-time-all-or-nothing)), and a restore does not start either.
  - A drift comparison that finds the element on its committed revision again clears both: `Drifted` is `False`, and the `Degraded` condition is removed. It needs no new session and no new commit, so undoing the change on the element is enough.
  - A commit clears it too: a release that reactivates the committed revision, or one that promotes another.
  - Only the `CommittedMismatch` reason clears this way. An epoch that recovery left `Degraded`, with reason `NoEligibleRecovery` or `RecoveryUnverified`, stays `Degraded` when a drift comparison matches, because the agent confirmed no revision for it. So does `NothingCommitted`, which has no commit to compare with.
- **Events.** The agent records one `Warning` event, `Drifted`, on the deployment when drift starts, and one `Normal` event, `DriftCleared`, when it clears. The first names up to three paths and counts the rest. Neither holds a config value.
- **After a restart.** The agent keeps its last comparison in memory. A new agent leaves `Drifted` and `status.drift` as they are until it has compared, which is after its first session's own comparison.

Drift is not a loss of health: `Ready` stays as it is, and the rollout manager fails no domain for it. Drift that is still there at the next session is `Degraded`, which is one, until the element matches again.

- **`driftAction: Report`**, the default, only alerts.
- **`driftAction: Restore`** re-applies the committed revision as a new epoch under a standing authorization the policy names in `driftRestoreAuthorizationRef`. It is opt-in, and `Report` is the default.

**The standing authorization** is a `ReleaseAuthorization` of type `DriftRestore`. It differs from a `Release` in three ways:

- It never completes. The rollout manager sets it to `Started`, with reason `Standing`, when it first sees it, and it stays `Started` until it is deleted. It holds back no other authorization, and its `sequence` orders nothing: no release is cancelled or delayed for it, and its promotions leave a deployment's `releaseSequence` as it is.
- It selects deployments by name or label rather than naming revision and digest targets.
- It authorizes only reactivating each selected deployment's committed revision at its committed digest. It cannot promote a new revision, and the agent refuses a restore whose digest differs from the committed one.

Three decisions shape a restore:

- **The pinned digest is the activation dependency digest.** The rendered digest covers the interfaces the element has, so it changes when the drift added one. A restore carries the rendered digest of a fresh staging, and the agent renders again and compares it, as for any promotion.
- **A label selector matches labels copied from the `Enrollment`.** The controller is the only writer of a deployment. It copies the enrollment's labels to the deployment and keeps them in step, except keys under `comet.datumapis.com/`, which stay the deployment's own.
- **The change-class rule does not apply.** A restore names no failure domain, whatever class its staged change has (see **Naming failure domains** in [Running a release](#running-a-release)). The reviewed authorization and the policy's opt-in take the place of naming each domain. A restore is held to pausing, the failure-domain budget and the health checks of any activation.

**When a restore starts.** The rollout manager restores a deployment only when all of these hold:

- **The deployment.** It is `Drifted` on `Managed`, and not paused, retired or `Degraded`. Its element is `Active` and `Ready`.
- **The policy.** Its rollout policy has `driftAction: Restore` and names an existing `DriftRestore`, which has started and whose selector matches the deployment. When the named authorization is missing, of another type or does not select the deployment, the drift is only reported, and the controller records one `Warning` event, `RestoreNotAuthorized`, on the deployment.
- **No retry.** Its last epoch ended `Committed` or `Recovered`. A restore that failed, that the agent refused or that it never sent is therefore not promoted again. After a refused or unsent restore the element is unchanged and still healthy, and the next release that commits at the deployment allows a restore again. A failed restore is different, as **A restore that fails** below says.
- **A commit that still counts.** The journal's `committed` entry is under the deployment's current UID and above `spec.managedFromEpoch`, and it is the commit that status reports. After a rebind, or a move to `Baseline` and back, the drift is only reported until the next release commits: the baseline can have changed since the older commit.
- **One drift, one restore.** `status.drift.detectedAt` is later than the commit's `committedAt`. A `Drifted` condition from before the commit, which the agent has not compared again yet, restores nothing. Neither does a difference that a restore left in place, because `detectedAt` keeps its time until the drift clears. Both times hold whole seconds, so a drift found in the second of the commit is only reported.
- **Releases go first.** No started `Release` or `EmergencyWithdrawal` still has the deployment to finish, and none has its failure domain in progress. A release overwrites the drift itself. In turn, a `Release` does not start a failure domain while the restore of one of its members is in flight.
- **The failure domain.** Every other member of its failure domain has a deployment that is healthy, not paused and has no epoch in flight, and the site has room under the policy's `maxUnavailable`. A member that is only `Drifted` is healthy. A restore in flight counts as its domain in progress, as **Between domains** in [Failure domains](#failure-domains-one-at-a-time-all-or-nothing) says, until its epoch ends or the agent refuses it. The members of one domain are restored one at a time, in name order, and a member that still waits holds the ones after it.

**Promoting a restore.**

- **The candidate.** The controller makes the committed revision the deployment's candidate, and the agent stages it against the element as it is now. A started release's hold on the candidate goes first. If the drift clears before the promotion, the candidate returns to the element's current revision and nothing is promoted. A staged result of `NoChange` promotes nothing either.
- **The promotion** is the next epoch, written by the same code as a release's. It has the revision and activation dependency digest of the journal's `committed` entry, the staged rendered digest, the activation settings from the policy, and the revoked prefixes carried over. It names no recovery target, because the schema refuses one equal to the active revision, so a restore that fails leaves the element `Degraded`. A committed revision that originates a prefix revoked since is not promoted, and the controller records `RestoreRefused`.
- **A restore that fails.** The element is `Degraded`, so it is not healthy, and no release starts in its failure domain while it is: an ordinary release waits with reason `WaitingForDomain`. The way out is a [repair](#repairs) that names the domain's members, the failed one with its committed revision and `reactivate`. The `RestoreFailed` event says so. Until the repair commits, the pair's partner is not restored either.
  - **How the repair finds the member.** A standing authorization does not fail and records no `status.leftBehind`, so the repair rules read the deployment: its last epoch was promoted under a `DriftRestore` that still exists, and ended `Degraded`. Every other check of a repair applies. A repair that leaves the member `Degraded` again fails and records it in its own `status.leftBehind`, for the next repair.
  - **Authorize the repair before the next release.** A `DriftRestore` holds no release back. An ordinary release to the domain therefore starts and then waits for the domain, and a repair authorized after it waits for that release, as for any started one. A repair authorized first runs, and the release waits for it.
  - **When only `Baseline` is left.** The repair rules read the member's last epoch and nothing older. Once the agent has refused a repair's epoch there, or the standing authorization is deleted, a repair of the member is cancelled with reason `NotLeftBehind`. Case 3 of [Getting out of a failed release](#getting-out-of-a-failed-release) then clears it, as it does for a repair held back by a started release: set the `Enrollment` to `source: Baseline` with a `sourceHandoff`, load that baseline on the element, and return it to `Managed`.
- **A change that keeps coming back.** One drift is restored once, and a new drift is restored again. If another writer puts its change back after each restore, each restore can be as disruptive as its staged change, so each further restore waits longer:
  - **The record.** The controller counts the restores it promoted in a row at a deployment in `status.driftRestore`: `count`, the `epoch` of the last restore and `lastPromotedAt`, the time on the controller's clock at which it recorded that restore. It is the one status field of a deployment that the controller writes. It counts a restore when it first sees its epoch as the active one, so a restore is counted once, also across a restart.
  - **The delays.** The first restore runs at once. The next one starts no sooner than 5 minutes after `lastPromotedAt`, and the ones after it no sooner than 10, 20 and 40 minutes after the restore before them. Once `count` is 5, so from the sixth restore in a row on, the wait is 1 hour, which is the ceiling. The values are fixed in the controller, and no policy field sets them.
  - **While a restore waits,** the deployment stays `Drifted` and keeps its `status.drift`, and its candidate stays the committed revision. The controller records one `Warning` event, `RestoreDelayed`, on the deployment, which names the time the wait ends. The wait is a deadline, so the controller runs the authorization again when it ends. A member that waits holds no other member of its failure domain, and restores in other failure domains run as before.
  - **The reset.** `count` returns to 0 when an epoch after the last restore commits at the deployment, which only a release or a repair promotes, or when the deployment has been free of drift for 24 hours: `Drifted` has been `False` that long, by its `lastTransitionTime`. A restore then runs at once. A drift that returns sooner does not reset the count, however long the restore before it waited.
  - **To stop the restores** altogether, set `driftAction: Report`, pause the `Enrollment` or delete the authorization.
- **Afterwards.** Once the restore commits or fails, the candidate follows the element's intent again. A restore that the agent refused keeps its candidate until the next release promotes there: another candidate is a new generation of the deployment, for which the agent's refusal no longer counts.
- **The agent** accepts a restore in place of a release's target check (see [Accepting an epoch](#accepting-an-epoch)). The authorization must exist with the promoted UID, its selector must match the deployment's name or labels, and the promoted revision and activation dependency digest must equal the journal's `committed` entry, which must be one that still counts. Each is a final `PromotionRefused`. Every other check applies, so a stale rendered digest is a final `DigestMismatch`, and a revision that originates a revoked prefix is refused.
- **Events.** The controller records `RestoreStarted`, `RestoreCommitted`, `RestoreFailed`, `RestoreRefused` and `RestoreDelayed` on the deployment, each naming the authorization and the epoch. It holds the restores in flight in memory, so one that ends while no controller runs gets no closing event, and none is recorded twice.

- Changes outside owned paths are not watched.
- `comet element diff <element>` runs the same comparison from a workstation.

**Keeping a hands-on change.** An operator who changes an owned path during an incident pauses the element's `Enrollment`, waits for any epoch in flight to commit or roll back, makes the change, then runs `comet element import` to turn the element's state into an intent change for review. Once that is released the `Enrollment` is unpaused.

## Galactic integration

Galactic stands on its own, and comet integrates with it. Galactic's API, controllers and release pipeline are unchanged: it never imports, calls or waits on comet, and a site runs its whole underlay with no comet installed. comet's core never reads a Galactic object or imports a Galactic package. The only dependency is from one optional comet module to Galactic's API.

**How Galactic already models the other end.** A `FabricTopology` generates only the local side of each session, from `FabricEndpoint` records. An endpoint whose `cell` is not the topology's own is remote: the cell knows it "through this record alone" and reports it `Ready` with reason `Remote`. The cell at the other end is expected to generate the reciprocal peer from the same records.

A network element therefore needs no Galactic change. It is a `FabricEndpoint` in a cell name no Galactic topology generates for, and `comet-galactic` plays that cell's generator.

**`comet-galactic`** is a separate controller that comet ships, installed only at sites running Galactic, with read-only RBAC on Galactic's fabric kinds.

- **Reads:** `FabricEndpoint` records carrying the annotation `comet.datumapis.com/network-element`, and the relationships in the site's `FabricTopology` that select them.
- **Writes:** for each relationship that pairs a Galactic member router with such an endpoint, the element side as a `BGPNeighbor`, with any peer group it references, labeled `managed-by: comet-galactic`. It copies the fields that mean the same in both vocabularies from the endpoint records and the relationship's settings. Galactic keeps writing the node side as a `BGPPeer`.
- **Writes nothing else.** Interfaces, VLANs, the element's `BGPInstance`, policies and uplinks stay authored in the deployment repo.
- **Reports:** a missing element or a field it cannot map is a condition on the `BGPNeighbor` and an event, never a silent skip.
- **Reports the node side:** on each `BGPNeighbor` it wrote, `status.galactic` holds `node`, `peerState` and `fabricRevision`, all strings. `peerState` is `status.sessionState` of the member router's `BGPPeer` toward the element's address. `node` and `fabricRevision` are `spec.target.nodeName` and `status.appliedRevision` of the `FabricRouterDeployment` whose `spec.routerRef` names the member router. A router with no peer or no deployment leaves the matching fields empty. It reports this on every neighbor it owns, including one whose relationship has ended or whose topology Galactic holds, finding the peer by the member router and address the neighbor records. A neighbor whose peer is gone reports an empty `peerState`. The module watches `BGPPeer` and `FabricRouterDeployment` and updates the status when either changes, with no polling, so the read-only RBAC also covers `FabricRouterDeployment`.
- **Shares the status.** `comet-controller` writes the neighbor's other conditions in the same status. The module applies its own fields (`ElementFound` and `status.galactic`) with server-side apply under its own field manager, so neither writer removes the other's. Only `comet-controller` writes the top-level `status.observedGeneration`; the module's conditions carry their own `observedGeneration`.

**Releases stay separate.** A session's two ends go out through two independent pipelines, one release each.

1. **Adding a session:** in any order. Whichever side lands first waits idle, which BGP tolerates. Galactic waits for nothing.
2. **Removing a session:** the node side first. Galactic retains a session it no longer generates until an end is out of service or `spec.drain` names the endpoint. `comet-galactic` deletes the `BGPNeighbor` only after it observes the node-side `BGPPeer` gone. All the waiting is in comet.
3. **Changing a session:** two releases. A change both ends must agree on, such as an ASN, drops the session between them, as it does today.

**One place to work.** `comet element show <name>` lists an element's sessions with the Galactic node, peer state and fabric revision at the other end. The CLI reads that from `comet-galactic`'s status on the `BGPNeighbor`, so its default build links no Galactic code. The CLI could also add or remove a relationship by writing Galactic's `FabricTopology` as an ordinary API client. That is not part of this design.

**Failure behavior.**

- **The module is down:** existing sessions are untouched. New relationships get no element side until it returns.
- **comet is not installed:** Galactic works as it does today.
- **Galactic changes its API:** only the module needs updating.

**Limits.**

- Galactic's generator does not yet generate sessions toward an endpoint that names an interface, so link-local and unnumbered sessions between a node and an element are not covered. Numbered sessions are.

**Prerequisite.** The module reads `FabricTopology`, so a site has to describe its node-to-element sessions with `FabricTopology` before the module has anything to generate from.

### Relationship to Galactic's APIs

No CRD moves. comet adds network element kinds, and Galactic keeps its own.

| Stays in Galactic | New in comet | Untouched |
|---|---|---|
| `BGPRouter`, `BGPPeer` and the policy kinds, `FabricEndpoint` and `FabricTopology`, and the fabric revision, deployment and release kinds. They model FRR on Galactic nodes | The 19 kinds above. They model network elements | network-services-operator's Networks, Network Contexts and Subnets, which are tenant-facing |

BGP is therefore modeled twice. The kind names differ (`BGPPeer` and `BGPNeighbor`), so `kubectl get` never resolves one system's name to the other's objects. Galactic does not adopt comet's BGP kinds, for three reasons:

- It would make Galactic's routing API depend on comet's releases.
- Galactic's kinds carry FRR-only fields that comet would have to refuse or absorb.
- Galactic's kinds are already in use, and migrating them gains nothing without a third consumer.

## Security

- **One credential holder.** The agent is the only principal with element credentials. Each site has its own agent identity and per-element client certificates in Secrets only that agent can read. The controller has no RBAC on those Secrets.
- **Authentication.** gNMI uses mutual TLS. The agent presents a per-element client certificate and verifies the element's server certificate against the CA the element's `gnmi` settings name, with strict server-name checking. There is no insecure fallback, and a TLS failure is a hard refusal.
- **Account.** Elements map each request to a local account. Some take the username from the certificate, and others require a username in the gNMI call credentials on every request. The credentials Secret therefore holds the certificate, its key, and an optional username and password.
- **Identity.** After connecting, the agent compares the reported serial with inventory and refuses a mismatch.
- **Authorization on the element.** The agent's account is restricted to owned paths where the platform allows it. Where it cannot be, the agent's never-owned check is the only guard.
- **Secrets.** The only secrets are the agent's own credentials for reaching elements. Intent, revisions, status and events contain none, because the design models no BGP session authentication. Leaving it out keeps secret handling out of revisions, digests, providers and recovery. Adding it needs two things designed and security-reviewed first: how a provider renders a key a platform wants in its own encoded form without seeing the secret, and a keyed digest that proves the same secret was staged and applied.
- **Providers** have no egress, no RBAC and no Secrets.
- **Audit.** Every promotion, apply, recovery and drift restore is an event tied to its authorization and epoch.
- **Who can release.** `ReleaseAuthorization`, `RolloutPolicy` and `Enrollment` reach the cluster only through the deployment repo's reviewed Git path.
- **Writer labels.** Admission ties each `managed-by` value to one identity (see [API](#api)), so a writer cannot create or take over another writer's objects.
- **The Fleet sync's credential.** The central sync holds one credential per site cluster, each issued in and revocable by that cluster. It keeps them, and its Fleet credential, in a namespace of its own, `comet-fleet-sync`. An agent's access to Secrets stops at `comet-system`, so a cluster can be both the central cluster and a site and no agent reads them. In a site cluster, the credential's RBAC allows only `NetworkElement` objects and their status in `comet-system`, and no Secrets. Admission further limits it to objects labeled `managed-by: fleet-sync`, to the fields the sync owns, and to elements whose `spec.site` is that cluster's site. It cannot write `spec.reach`, bindings, intent, deployments or authorizations, so a compromised sync cannot push config. What it can do is mark elements `Decommissioning`, change a serial so the agent refuses the element, or regroup failure domains. The first two only stop activations. A failure-domain change shows as a field change on the `NetworkElement`, and the rollout manager refuses to start a domain whose membership changed since it first saw the release.

Certificate issuance and rotation, and CLI credentials, are not designed yet.

## Deployment

One installation per cluster that can reach a site's element management network. A Galactic cell cluster is the natural home where a site has one. A site without one runs comet in the nearest cluster with management reach.

**From the comet repository.** A container image per component, built by GoReleaser next to the CLI archives, and a Kustomize OCI bundle, `comet-kustomize`, with the CRDs and manifests.

| Workload | Shape | Access |
|---|---|---|
| `comet-controller` | Deployment, 2 replicas, leader-elected, one active. It does not start without `--leader-elect` | No element credentials or network access. Reads intent, elements and enrollments, writes revisions, deployment specs, the drift restore record in deployment status, resolved bindings, enrollment status and release status |
| `comet-agent` | Deployment, 2 replicas, leader-elected, one active | Runs only on nodes that reach the management network. Egress only to the management prefixes on the gNMI port and to provider Services. Reads revisions, deployment specs and its credential Secrets. Writes element status, the declaration in `Platform` status, deployment status and journals |
| `comet-provider-<name>` | Deployment, 2 replicas, stateless | From the private repository, pinned by digest. No RBAC, no Secrets, all egress denied. Only the agent may connect |
| `comet-inventory-fleet` | Deployment, 2 replicas, leader-elected, optional. Runs once, centrally, in the namespace `comet-fleet-sync`. The central cluster may also be a site | Reads Fleet's inventory kinds. Writes `NetworkElement` to each site cluster with a per-cluster credential limited as described under [Security](#security) |
| `comet-galactic` | Deployment, 2 replicas, leader-elected, optional | Reads Galactic's fabric kinds. Writes the `BGPNeighbor` and `BGPPeerGroup` objects it manages |

**From the deployment repo, per cluster.**

- Flux Kustomizations install the OCI bundle per cluster, and a site opts in explicitly.
- Each site's directory holds its `Platform`s, `NetworkElementBinding`s, the device-type-to-platform table, intent, enrollments, rollout policy and release authorizations, plus the provider Deployments with their pinned private images. That repository is private, so naming vendors there is fine.
- Where Galactic runs, each element's `FabricEndpoint` record joins the node records in the site's Galactic topology, annotated with its `NetworkElement`.
- Client certificates come through the cluster's secret delivery, never through Git.
- A check in the deployment repo enforces that each element serial and management address appears in exactly one cluster. Admission cannot see across clusters, and two agents managing one element would fight.

**Reconnects.** The agent retries a lost or refused session with a delay that doubles from 1 second to at most 2 minutes. The delay starts when an attempt ends, and one attempt can take up to 3 minutes 40 seconds: 20 seconds for each of an element's addresses, of which there are at most 8, then 1 minute to read its identity.

**Sizing.** One active agent holds every session for a site. That suits a site of tens of elements. A soak test at 100 fake elements proves it, and sharding is designed only if that test fails.

**Rollout order.** Lab clusters first, then staging, then production. Each cluster enrolls its elements through Baseline, Shadow and Managed independently.

### Admission

Every `comet-controller` replica serves the webhooks, leader or not. These flags configure the writer rules under [API](#api):

| Flag | Meaning |
|---|---|
| `--writer-identity=<label value>=<username>` | The one username behind a `managed-by` value. Repeat it for each value. `deployment-repo`, `comet-controller` and `comet-agent` are required. While `fleet-sync` or `comet-galactic` is unset, admission refuses its label |
| `--site=<site>` | The site this cluster serves. Required with `--writer-identity=fleet-sync=...`. The sync may write only elements whose `spec.site` is this site, and may not set `spec.reach`. On status it may change only the `InventorySynced` condition, `status.inventorySyncedTime` and `status.networkPorts` |
| `--installation-namespace` | The namespace that holds comet objects, `comet-system` by default |
| `--namespace-controller-username`, `--garbage-collector-username` | The two Kubernetes controllers below, for a cluster that does not run them under their usual ServiceAccounts |

The controller does not start if a required writer is missing, `fleet-sync` is set without `--site`, or one username stands for two writers. Delete an optional component's objects before you remove its identity, because no writer can change them afterwards.

**Kubernetes' own requests.** Two controllers may change comet objects without being their writer, and only to finish a deletion:

- The namespace controller may delete comet objects, so that a namespace can be deleted.
- The garbage collector may remove its `foregroundDeletion` and `orphan` finalizers from an object that is already being deleted. It may not delete an object, so comet objects do not use owner references.

**Releases under way.** Not even its writer may delete a `Release` or `EmergencyWithdrawal` that has started and is still outstanding, because the agent refuses a promotion whose authorization is gone. The namespace controller still may.

**Emergency changes.** No user or group skips the writer rules. A cluster admin changes or deletes an object by impersonating its writer's username, which admission checks, and the group `system:masters`, which RBAC lets through. The writer's own role does not allow every such change: the controller's role, for one, has no `delete` on `configdeployments`, and is not given one. To remove an element that Fleet no longer lists, or a deployment as the controller:

```sh
kubectl --as=<username of fleet-sync> --as-group=system:masters -n comet-system delete networkelement <element>
kubectl --as=<username of comet-controller> --as-group=system:masters -n comet-system delete configdeployment <deployment>
```

Without the group, RBAC refuses the second command. With the group but another username, admission refuses both. The audit log records the admin and the writer. Anyone who may impersonate a writer's ServiceAccount, or create a token or a pod for it, can write as that writer.

**While no controller replica runs,** the webhooks fail closed and nobody can write a comet object:

- Flux cannot apply intent, and the agent cannot write its journal or any status. The agent treats this like an API outage.
- An update that changes only labels or finalizers is refused too. An object with a finalizer that is already being deleted therefore stays until a replica is back.
- An admin who cannot bring a replica back can delete the `ValidatingWebhookConfiguration`. No writer rule applies until it is installed again.

**Install and uninstall order.** Create the serving certificate, then start the controller, and install the webhook configuration once a replica is ready. To uninstall, delete the webhook configuration before the controller and the namespace. Otherwise the namespace never finishes deleting, because nothing is left to admit the deletion of its comet objects.

## Operations

**Metrics.**

- Controller: revisions pending promotion, releases by phase, elements by source and readiness, deployments `Degraded`, `Drifted` or in `RecoveryConflict`, and stuck targets. They are gauges, counted from the controller's cache at each scrape, and every label value is always reported, so a gauge reads 0 once the last object it counted is gone. Only the leader exports them: a standby reports none of these series, so an alert must not read a missing series as 0. `Drifted` stays 0 until the agent reports drift.

  | Gauge | Labels | Counts |
  |---|---|---|
  | `comet_revisions_pending_promotion` | | `Managed` deployments whose candidate is not their active revision |
  | `comet_release_authorizations` | `type`, `phase` | Authorizations; phase `None` before the controller first sees one |
  | `comet_release_authorizations_failed` | `type`, `recovery_verified` | `Failed` authorizations, with and without `recoveryVerified` |
  | `comet_network_elements` | `source`, `ready` | Elements by their `Enrollment`'s source, `None` without one, and `Ready` |
  | `comet_config_deployments_with_condition` | `condition` | Deployments with `Degraded`, `Drifted` or `RecoveryConflict` `True` |
  | `comet_release_stuck_targets` | `reason` | Releases with `TargetStuck`, by the agent's reason; an unknown one counts as `Other` |
- Agent: activations by stage and outcome, apply and stabilization durations, gNMI session state per element, subscription resyncs, and the heartbeat. As with the controller, only the leader exports them. Every label value of a counter is reported from the start, at 0, and an element's or a deployment's series go once the agent stops serving it.

  | Metric | Type | Labels | Measures |
  |---|---|---|---|
  | `comet_agent_activations_total` | counter | `stage`, `outcome` | Journal writes that move an epoch on: `accept` (`Accepted`, `Refused`), `apply` (`Applied`, `ApplyFailed`), `commit` (`Committed`, `HealthCheckFailed`), `recover` (`Recovered`, `Degraded`) |
  | `comet_agent_apply_duration_seconds` | histogram | | From an epoch's Set to its answer or failure |
  | `comet_agent_stabilization_duration_seconds` | histogram | | From the answer to the commit or the failed health check, the confirmation included |
  | `comet_agent_gnmi_session_state` | gauge | `namespace`, `element`, `state` | 1 for the state of the session to the element (`Connecting`, `Verified`, `Refused`, `Failed`, `Lost`), 0 for the others |
  | `comet_agent_subscription_resyncs_total` | counter | `subscription` | Subscriptions opened again after one ended on a live session: `config` (staging), `stabilization`, `committed` |
  | `comet_agent_heartbeat_timestamp_seconds` | gauge | `namespace`, `deployment` | The `status.heartbeatTime` last written, in Unix seconds |

  **Heartbeat.** The agent writes `status.heartbeatTime` and `status.agentVersion` on each deployment it serves, with every status change and at least every 30 seconds, the interval Galactic's fabric agent uses. No event reports that an agent is still alive, so a timer on the agent's clock queues each deployment 30 seconds after its last heartbeat: the one exception to watching for changes. A standby runs neither the timer nor the reconcilers that write status, so it writes no heartbeat.
- Fleet sync and Galactic module: time since last successful sync, objects written, mapping failures.

**Events.** The rollout manager emits `events.k8s.io` events about each `ReleaseAuthorization`, and each note starts with the authorization's type, name and sequence: `ReleaseStarted`, `Promoted` (one per promotion, a return included, related to the deployment), `DomainStarted`, `DomainReturning` (a member failed and the domain returns), `DomainRolledBack`, `DomainSplit`, `DomainStopped` (a repair stopped at the member it names), `TargetStuck`, `ReleaseCompleted`, `ReleaseFailed`, `ReleaseCancelled` and `RecoveryVerified`, whose note also says when repairs have dealt with a split domain. They come from the change between the status read and the status written, and only a write that succeeds emits them, so a second reconcile, or a new leader, emits none again. The events of a drift restore are about the deployment instead, as [Drift](#drift) says, because a standing authorization has no status that changes.

The agent emits an event about the deployment for each journal write that moves an epoch on, and each note starts with the authorization and the epoch: `EpochAccepted`, `PromotionRefused` (with the refusal's reason), `EpochApplied`, `ApplyFailed`, `EpochCommitted`, `HealthCheckFailed`, `EpochRecovered` and `EpochDegraded`, as well as `RecoveryWaiting`. They come from the change between the journal read and the journal written, by the same rule. It also emits `Drifted` and `DriftCleared` about the deployment, one for each time drift starts or clears, from the status before and after a patch that succeeded (see [Drift](#drift)).

**Alerts.** Any deployment `Degraded`, `RecoveryConflict` or `Drifted`. An element unreachable for 10 minutes. An agent heartbeat older than `heartbeatTimeoutSeconds`. A release `Failed` without `recoveryVerified`. A release target stuck past `--stuck-target-after`. `InventorySynced` stale past its threshold.

**Rollback.**

- **One element:** promote the previous revision, or let the agent's recovery target do it.
- **comet itself:** scale the controller and agent to zero. Elements keep their committed config, and their baseline config can still be loaded by hand.
- **Revisions** are never edited, so going back is always a promotion of an existing digest.
