# Galactic field mapping

comet's intent kinds and Galactic's BGP kinds model some of the same things. Where a comet field means the same as a Galactic field, it has the same name and shape, so `comet-galactic` copies it unchanged (see [Intent](../design.md#intent) and [Galactic integration](../design.md#galactic-integration)). This document lists every such pair.

comet's core imports nothing from Galactic; only `comet-galactic` does (see [Import rules](../../CLAUDE.md#import-rules)). The Galactic side was read at the commit tagged `v0.13.1`, the version `go.mod` requires:

Galactic revision: `b31d3637c5e357a85cd3a0fb74a08ff47ae4d19c`

Galactic paths are in `api/network/v1alpha1` of `github.com/datum-cloud/galactic` at that revision. `TestGalacticFieldMapping` in `api/v1alpha1` checks that every comet path below exists in comet's types and that the revision above is a full commit SHA. That test reads no Galactic type, because the API package cannot import it; the envtests of `internal/galactic` run the mapping against Galactic's own types and CRDs at the `go.mod` version. Every Galactic path below was resolved field by field, through the Go types at the pinned revision, when the revision was last set. Repeat that check when you refresh the pin (see the last section).

## How to read the table

- **comet path** and **Galactic path** name a field by kind and JSON path. `[]` marks a list; a path that ends at a struct covers every field below it.
- **Copy** means the field has the same name and meaning on both sides, and every value Galactic accepts is valid in comet unchanged, so `comet-galactic` copies it as is. Where comet's range is wider, the note says so.
- **Derived** means the meaning matches but the shape differs, so `comet-galactic` computes the comet value. The note says how.
- **Not copied** marks a field that `comet-galactic` does not read, for the reason in the note.

Where Galactic has several paths for one setting, the first is where `comet-galactic` reads it, and the rest have the same type.

## BGPNeighbor and BGPPeerGroup

`comet-galactic` writes the element side of a session as a `BGPNeighbor`, from the `FabricEndpoint` records and the `FabricTopology` relationship that pairs a Galactic router with the element. Only mesh and reflection relationships pair records, so the settings come from `spec.mesh[].settings`, and from `spec.reflection[].reflector` or `spec.reflection[].client`, whichever side the element is on; an external relationship pairs members with addresses and yields nothing. A reflector element's sessions also set `routeReflectorClient` on every family, as Galactic's generator does for the peers it writes toward clients.

| comet path | Galactic path | Kind | Note |
|---|---|---|---|
| `BGPNeighbor.spec.peerASN` | `FabricEndpoint.spec.asn`; `BGPPeer.spec.peerASN` | Copy | The Galactic router's ASN, read from its endpoint record. int64, 1 to 4294967295 on both sides |
| `BGPNeighbor.spec.address` | `FabricEndpoint.spec.addresses`; `BGPPeer.spec.address` | Derived | The Galactic router's address in the session's family: `addresses.ipv4` or `addresses.ipv6`. `BGPPeer.spec.address` has the same type (an IP address string) |
| `BGPNeighbor.spec.description` | `BGPPeer.spec.description` | Copy | At most 80 characters, one line. `comet-galactic` leaves it unset: Galactic's generator sets none on the peers it writes |
| `BGPNeighbor.spec.peerGroupRef` | `FabricTopology.spec.mesh[].settings.peerProfileRef`; `BGPPeer.spec.peerProfileRef` | Derived | Same shape (`name`). The referent differs: `comet-galactic` writes a `BGPPeerGroup` from the `BGPPeerProfile` and points at it |
| `BGPNeighbor.spec.transport.ebgpMultihopTTL` | `FabricTopology.spec.mesh[].settings.transport.ebgpMultihopTTL`; `BGPPeerTransport.ebgpMultihopTTL` | Copy | 1 to 255 |
| `BGPNeighbor.spec.transport.advertisementIntervalSeconds` | `FabricTopology.spec.mesh[].settings.transport.advertisementIntervalSeconds`; `BGPPeerTransport.advertisementIntervalSeconds` | Copy | 0 to 600 |
| `BGPNeighbor.spec.transport.connectRetrySeconds` | `FabricTopology.spec.mesh[].settings.transport.connectRetrySeconds`; `BGPPeerTransport.connectRetrySeconds` | Copy | 1 to 65535 |
| `BGPNeighbor.spec.transport.extendedNextHop` | `FabricTopology.spec.mesh[].settings.transport.extendedNextHop`; `BGPPeerTransport.extendedNextHop` | Copy | Both ends of an IPv6 session that carries IPv4 unicast need it |
| `BGPNeighbor.spec.transport.localAddress` | `FabricTopology.spec.mesh[].updateSource`; `BGPPeer.spec.updateSource` | Derived | Not copied: Galactic allows only Linux interface names of up to 15 characters, and elements name interfaces differently. For `updateSource: EndpointAddress`, `comet-galactic` sets the element's own address on the transport |
| `BGPNeighbor.spec.holdTime` | `BGPPeer.spec.holdTime` | Copy | Left unset by `comet-galactic`: the generator sets none on the peers it writes. `metav1.Duration`, 0 or 3s to 65535s, the RFC 4271 range. Galactic sets no upper bound, but a hold time above 65535s does not fit BGP's 16-bit field, so no working Galactic value is refused |
| `BGPNeighbor.spec.keepaliveTime` | `BGPPeer.spec.keepaliveTime` | Copy | Left unset by `comet-galactic`, as `holdTime`. `metav1.Duration`, 0 or 1s to 21845s, and less than a non-zero `holdTime`. Galactic allows 0 to 30s with keepalive at most a third of hold, which fits, except a sub-second value, which BGP's whole-second timers cannot carry |
| `BGPNeighbor.spec.bfd.enabled` | `FabricTopology.spec.mesh[].settings.transport.bfdProfile`; `BGPPeerTransport.bfdProfile` | Derived | A set `bfdProfile` means `enabled: true` |
| `BGPNeighbor.spec.bfd.detectMultiplier` | `FRRRouterParameters.spec.bfdProfiles[].detectMultiplier` | Not copied | Left unset, so the element's platform keeps its own timer. Reading it would need RBAC on `FRRRouterParameters`, which is not one of the fabric kinds the design grants. Galactic's `BGPPeer.spec.bfd` (microseconds, EVPN router only) is not used |
| `BGPNeighbor.spec.bfd.receiveIntervalMilliseconds` | `FRRRouterParameters.spec.bfdProfiles[].receiveIntervalMilliseconds` | Not copied | As `detectMultiplier` |
| `BGPNeighbor.spec.bfd.transmitIntervalMilliseconds` | `FRRRouterParameters.spec.bfdProfiles[].transmitIntervalMilliseconds` | Not copied | As `detectMultiplier` |
| `BGPNeighbor.spec.addressFamilies[].afi` | `BGPPeer.spec.addressFamilies[].afi` | Copy | `ipv4`, `ipv6` or `l2vpn` |
| `BGPNeighbor.spec.addressFamilies[].safi` | `BGPPeer.spec.addressFamilies[].safi` | Copy | `unicast` or `evpn`, with the same pairing rules |
| `BGPNeighbor.spec.familySettings[].afi` | `FabricTopology.spec.mesh[].settings.familySettings[].afi`; `BGPPeerFamilySettings.afi` | Copy | List key with `safi` |
| `BGPNeighbor.spec.familySettings[].safi` | `FabricTopology.spec.mesh[].settings.familySettings[].safi`; `BGPPeerFamilySettings.safi` | Copy | |
| `BGPNeighbor.spec.familySettings[].softReconfigurationInbound` | `BGPPeerFamilySettings.softReconfigurationInbound` | Copy | |
| `BGPNeighbor.spec.familySettings[].prefixLimit.maximum` | `BGPPeerFamilySettings.prefixLimit.maximum` | Copy | |
| `BGPNeighbor.spec.familySettings[].prefixLimit.warningThresholdPercent` | `BGPPeerFamilySettings.prefixLimit.warningThresholdPercent` | Copy | |
| `BGPNeighbor.spec.familySettings[].prefixLimit.action` | `BGPPeerFamilySettings.prefixLimit.action` | Copy | `WarnOnly`, `Restart` or `Shutdown` |
| `BGPNeighbor.spec.familySettings[].prefixLimit.restartMinutes` | `BGPPeerFamilySettings.prefixLimit.restartMinutes` | Copy | |
| `BGPNeighbor.spec.familySettings[].sendCommunity` | `BGPPeerFamilySettings.sendCommunity` | Copy | Same shape, taken from the element's own side of the relationship, which is the one Galactic's generator applies to the peers on the other end: `settings` of a mesh, `reflector` or `client` of a reflection |
| `BGPNeighbor.spec.familySettings[].allowASIn` | `BGPPeerFamilySettings.allowASIn` | Copy | As `sendCommunity` |
| `BGPNeighbor.spec.familySettings[].importPolicyRef` | `BGPPeerFamilySettings.importPolicyRef` | Copy | As `sendCommunity`. A copied name refers to a `PolicyDefinition` that the deployment repo must author, since `comet-galactic` writes no policy |
| `BGPNeighbor.spec.familySettings[].exportPolicyRef` | `BGPPeerFamilySettings.exportPolicyRef` | Copy | As `importPolicyRef` |
| `BGPNeighbor.spec.familySettings[].nextHopMode` | `BGPPeerFamilySettings.nextHopMode` | Copy | As `sendCommunity` |
| `BGPNeighbor.spec.familySettings[].routeReflectorClient` | `BGPPeerFamilySettings.routeReflectorClient` | Copy | As `sendCommunity`. Galactic's relationships set it, never the settings, so `comet-galactic` also sets it to true on every family of a session whose element is a reflector |
| `BGPPeerGroup.spec.peerASN` | `BGPPeerProfile.spec.peerASN` | Copy | |
| `BGPPeerGroup.spec.transport` | `BGPPeerProfile.spec.transport` | Derived | As the `BGPNeighbor.spec.transport` rows, field by field: four fields copy, `bfdProfile` maps to `spec.bfd`, and comet's `localAddress` has no Galactic source |
| `BGPPeerGroup.spec.bfd` | `BGPPeerProfile.spec.transport.bfdProfile` | Derived | As the `BGPNeighbor.spec.bfd` rows |
| `BGPPeerGroup.spec.addressFamilies[]` | `BGPPeerProfile.spec.addressFamilies[]` | Copy | As the `BGPNeighbor.spec.familySettings[]` rows, field by field |

`BGPNeighbor.spec.interface` has no Galactic counterpart. It names the element's interface toward a link-local peer, for an unnumbered session. Galactic's `FabricEndpoint.spec.interface` names the Galactic router's own interface, and its generator does not yet generate sessions toward an endpoint that names one, so `comet-galactic` has nothing to derive it from.

Galactic's `frr` blocks have no comet field and are dropped. Every other family setting is copied from the element's own side of the relationship, so the element ends up with the settings Galactic's generator would write for a router of the element's role. A relationship that names a peer profile yields one `BGPPeerGroup` per element and profile, and each neighbor names it; the neighbor then sets no `addressFamilies`, and the group carries them. A relationship whose profile does not exist yields no neighbor until it does.

## BGPInstance

`comet-galactic` does not write `BGPInstance`. These pairs record that the fields mean the same.

| comet path | Galactic path | Kind | Note |
|---|---|---|---|
| `BGPInstance.spec.localASN` | `BGPRouter.spec.localASN` | Copy | |
| `BGPInstance.spec.routerID` | `BGPRouter.spec.routerID` | Copy | IPv4 dotted decimal |
| `BGPInstance.spec.addressFamilies[]` | `BGPRouter.spec.addressFamilies[]` | Copy | |
| `BGPInstance.spec.familySettings[].maximumPaths` | `BGPRouter.spec.familySettings[].maximumPaths` | Copy | comet allows 1 to 512 and Galactic 1 to 64, so every Galactic value fits |

## Policy and sets

`comet-galactic` writes no policy or set. These pairs record matching meaning for authors and providers.

| comet path | Galactic path | Kind | Note |
|---|---|---|---|
| `PolicyDefinition.spec.terms[].sequence` | `BGPPolicy.spec.terms[].sequence` | Copy | 1 to 65535, unique |
| `PolicyDefinition.spec.terms[].description` | `BGPPolicy.spec.terms[].description` | Copy | |
| `PolicyDefinition.spec.terms[].action` | `BGPPolicy.spec.terms[].action` | Copy | `permit` or `deny` |
| `PolicyDefinition.spec.terms[].match.any` | `BGPPolicy.spec.terms[].match.any` | Copy | Optional in comet, a plain bool in Galactic; the JSON is the same |
| `PolicyDefinition.spec.terms[].match.addressFamilies[]` | `BGPPolicy.spec.terms[].match.addressFamilies[]` | Copy | |
| `PolicyDefinition.spec.terms[].match.prefixSetRef` | `BGPPolicy.spec.terms[].match.prefixListRef` | Derived | Same shape; the referent is a `PrefixSet`, not a `BGPPrefixList` |
| `PolicyDefinition.spec.terms[].match.communitySetRef` | `BGPPolicy.spec.terms[].match.communitySetRef` | Copy | Referent is a comet `CommunitySet` |
| `PolicyDefinition.spec.terms[].match.largeCommunitySetRef` | `BGPPolicy.spec.terms[].match.largeCommunitySetRef` | Copy | |
| `PolicyDefinition.spec.terms[].match.localPreference` | `BGPPolicy.spec.terms[].match.localPreference` | Copy | comet allows up to 4294967295, the attribute's full range; Galactic's int32 stops at 2147483647 |
| `PolicyDefinition.spec.terms[].match.med` | `BGPPolicy.spec.terms[].match.med` | Copy | Range as `localPreference` |
| `PolicyDefinition.spec.terms[].set.localPreference` | `BGPPolicy.spec.terms[].set.localPreference` | Copy | Range as above |
| `PolicyDefinition.spec.terms[].set.metric` | `BGPPolicy.spec.terms[].set.metric` | Copy | Range as above |
| `PolicyDefinition.spec.terms[].set.origin` | `BGPPolicy.spec.terms[].set.origin` | Copy | |
| `PolicyDefinition.spec.terms[].set.asPath.prepend` | `BGPPolicy.spec.terms[].set.asPath.prepend` | Derived | Same meaning and range. Required in comet, which has no `replace`, and optional in Galactic, so a Galactic `asPath` without `prepend` has no comet form |
| `PolicyDefinition.spec.terms[].set.asPath.asn` | `BGPPolicy.spec.terms[].set.asPath.asn` | Copy | |
| `PolicyDefinition.spec.terms[].set.nextHop.self` | `BGPPolicy.spec.terms[].set.nextHop.self` | Copy | |
| `PolicyDefinition.spec.terms[].set.nextHop.address` | `BGPPolicy.spec.terms[].set.nextHop.address` | Copy | comet also checks it is an IP address |
| `PolicyDefinition.spec.terms[].set.standardCommunities` | `BGPPolicy.spec.terms[].set.standardCommunities` | Copy | `operation` and `values`, same rules |
| `PolicyDefinition.spec.terms[].set.largeCommunities` | `BGPPolicy.spec.terms[].set.largeCommunities` | Copy | comet bounds each number to 32 bits; Galactic accepts up to 10 digits |
| `PolicyDefinition.spec.terms[].set.deleteCommunitySetRef` | `BGPPolicy.spec.terms[].set.deleteCommunitySetRef` | Copy | |
| `PolicyDefinition.spec.terms[].set.deleteLargeCommunitySetRef` | `BGPPolicy.spec.terms[].set.deleteLargeCommunitySetRef` | Copy | |
| `PrefixSet.spec.prefixes[].prefix` | `BGPPrefixList.spec.entries[].prefix` | Copy | comet requires a network prefix (no host bits) |
| `PrefixSet.spec.prefixes[].ge` | `BGPPrefixList.spec.entries[].ge` | Copy | Same bounds rules |
| `PrefixSet.spec.prefixes[].le` | `BGPPrefixList.spec.entries[].le` | Copy | Same bounds rules |
| `CommunitySet.spec.type` | `BGPCommunitySet.spec.type` | Copy | `standard` or `large` |
| `CommunitySet.spec.entries` | `BGPCommunitySet.spec.entries` | Copy | Same formats. comet also bounds each number to its field (16 bits in a standard community, 32 bits in a large one) and accepts every well-known name the set action accepts, a superset of Galactic's four. Galactic accepts out-of-range numbers such as `4294967295:1`, which are not valid communities |
| `BGPNetwork.spec.prefixes` | `BGPAdvertisement.spec.prefixes` | Copy | comet requires network prefixes |
| `BGPNetwork.spec.policyRef` | `BGPAdvertisement.spec.policyRef` | Copy | Referent is a `PolicyDefinition` |
| `StaticRoute.spec.addressFamily` | `BGPStaticRoute.spec.addressFamily` | Copy | `ipv4` or `ipv6` |
| `StaticRoute.spec.destination` | `BGPStaticRoute.spec.destination` | Copy | |
| `StaticRoute.spec.action` | `BGPStaticRoute.spec.action` | Copy | `Discard` or `NextHop` |
| `StaticRoute.spec.nextHop` | `BGPStaticRoute.spec.nextHop` | Copy | |

## Galactic fields with no comet field

These Galactic fields have no comet counterpart, on purpose:

- **Session authentication:** `BGPPeer.spec.authSecretRef` and `BGPPeer.spec.authentication.password`. The design models no session authentication, so intent holds no secrets ([Security](../design.md#security)).
- **FRR-only settings:** every `frr` block, including `BGPPeerFamilySettings.frr.weight`, and `BGPPeerTransport.bfdProfile` as a name (it becomes `bfd`).
- **EVPN and SRv6 matches and actions:** `BGPPolicy` `evpnRouteType`, `vni`, `macAddress`, `set.color`, `set.source`, and `BGPAdvertisement` `vrfID`, `function`.
- **Inline lists and regexes in policy:** `match.prefixList`, `match.communityMatch`, `match.ipPrefix`, `match.asPathFilter`, `match.interface`, `set.communities`, `set.extCommunities`, `set.asPath.replace`. Sets replace the inline lists, and regex dialects differ between platforms.
- **Settings of Galactic's EVPN router only:** `BGPPeer.spec.bfd` (microseconds), `gracefulRestart`, `multiSession`, `routeMapIn`, `routeMapOut`, `nextHopSelf`, `removePrivateAS`, `sendCommunity`, `allowASIn`, `maximumPrefix`, `defaultOriginRoute`, `remotePort`, `ebgpMultiHop`.
- **Policy binding:** `BGPPolicy.spec.direction`. A comet policy takes its direction from the reference that uses it.
- **Prefix list entry order and action:** `BGPPrefixList.spec.entries[].sequence` and `.action`. A `PrefixSet` is a set, after OpenConfig; permit and deny belong to the policy term.
- **Advertisement sources and attributes:** `BGPAdvertisement.spec` `expiresAt`, `redistribute`, `originateFrom`, `aggregation`, `communities` and `localPreference`. A `BGPNetwork` originates listed prefixes only; attributes come from its `policyRef`.
- **Router placement:** `routerRef`, `routerSelector`, `targetRef`, `srv6Locator`, `nodeID`, `listenPort`. comet names its element with `networkElementRef`.

## Refreshing the pin

To move to a newer Galactic revision, resolve each Galactic path above through the Go types at the new commit, reading them with `git show <revision>:api/network/v1alpha1/<file>`. Update any row whose name, type or range changed, then update the revision line.
