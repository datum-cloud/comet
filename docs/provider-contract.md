# Provider contract

A platform provider is the gRPC service that renders comet's typed config for one family of network OS, as described in [the design](design.md#platform-providers). The contract between comet and a provider is the Go package `go.datum.net/comet/pkg/provider/v1alpha1`:

- `provider.proto` defines the `Provider` service (`Describe`, `Compile`, `Import`, `Normalize`) and its messages. Its proto package is `comet.provider.v1alpha1`.
- `provider.pb.go` and `provider_grpc.pb.go` are generated from it by `task generate`. Never edit them by hand.
- The rest of the package is the helpers both sides use. `Serve` runs a provider on a Unix socket, or on TCP with mTLS. `Dial` and `NewClient` return a client that refuses any payload whose transport it does not know. `CanonicalJSON` encodes typed config.

The package imports nothing under comet's `internal/`, so a provider in another repository can import it. A depguard rule (`public` in `.golangci.yaml`) enforces this for everything under `pkg/`.

## Third-party providers

Third-party providers are expected and welcome. comet is licensed AGPL-3.0-or-later, and a provider that links `pkg/provider` or any other comet package must comply with AGPL-3.0-or-later.

## Trust

Over TCP, a provider accepts any client whose certificate chains to the CAs it is given, and a client accepts any provider whose certificate chains to its CAs and names the server it dialed. Trust is CA-wide: nothing in the contract pins a single client or provider identity.

So issue provider and agent certificates from a dedicated CA that issues nothing else. If a provider trusted a shared issuer, any workload holding a certificate from that issuer could call it.

`Serve`, `ServerTLSConfig`, `Dial` and `ClientTLSConfig` refuse a config with no CAs, because Go would then fall back to the system roots and accept certificates from any public CA. `Dial` also refuses a config that skips server verification. On a Unix socket, the socket file's permissions are the access control.

## Versions

Two versions identify what a provider speaks:

| Version | Where | Changes when |
|---|---|---|
| Contract version | The package path and proto package, such as `v1alpha1` | The contract changes in a way that breaks either side |
| Semantics version | `Declaration.semantics_version`, per platform | The provider's output changes for the same input |

## Coverage

A coverage entry is `<Kind>.<json path>`, such as `Interface.spec.mtu`, and covers its field and every field under it.

`spec.networkElementRef` is not part of coverage. It names the element an object belongs to, and no provider renders it. A declaration may list it, and the entry has no effect. A provider must not refuse the field for a kind it covers any other field of.

`v1alpha1` first asked for every field a resource sets, this one included. The rule changed inside `v1alpha1`, although changing what a field means otherwise needs a new contract version, for two reasons: no release has carried the contract, and a declaration that lists the field is still accepted.

## Owned paths

comet compares what `Compile` rendered with the element's config under the platform's owned paths. It refuses a revision, and names the subtree, when that is unsafe.

- `Compile` returns only `replace` and `delete` operations. None overlap, and no path has a wildcard.
- The operations cover every subtree that the element can hold config in under the owned paths, also when the revision has nothing for it. A `delete` or an empty `replace` covers such a subtree. comet itself covers the interfaces that no `Interface` names.
- A value is JSON or JSON_IETF. If it holds the key of its list entry, the key is the one in the path.
- `Normalize` gives the same leaf the same path and the same JSON, whether it reads rendered config or config from an element.
- `Normalize` returns only leaves under the owned paths, with the same origin. Any other leaf is a provider error and nothing is staged. The one exception is the key leaf of a list entry above an owned path, such as `name` of the network instance that holds an owned subtree. comet ignores it.
- `Normalize` decides whether a subtree that `Compile` deletes was at its defaults, which is no change. An interface that comet itself deletes always counts as a change.
- A change-class rule of `NO_CHANGE` never makes a real difference count as `NoChange`. comet reports such a difference as `NonDisruptive`.

## Contract version

The contract version follows Kubernetes API versioning: `v1alpha1`, then `v1alpha2` and so on, then `v1beta1`, then `v1`.

A breaking change is never made in place, not even in an alpha version. It goes into a new package next to the old one, such as `pkg/provider/v1alpha2`. A comet release that calls the new version says so in its release notes. It also says which older versions it still calls.

A provider serves every contract version that the comet release it runs with calls. One provider binary can register several versions on one server.

### Breaking changes

Each of these needs a new contract version:

- Removing or renaming a service, RPC, message, field, enum or enum value.
- Changing a field's number, type or cardinality, such as from singular to `repeated`, or moving it into or out of a `oneof`.
- Changing what a field or value means, including the units, format or matching rules of a string. Examples: the `<Kind>.<json path>` form of a coverage entry, or what `*` matches in a path pattern.
- Requiring a field that was optional, or refusing a value that was accepted.
- Changing the bytes `CanonicalJSON` or `Canonicalize` produce for any input. Revision digests cover canonical JSON, so this would change every digest.
- Removing an exported Go identifier from the package, or changing its signature or behavior incompatibly.

### Non-breaking changes

These can go into the current contract version:

- Adding an RPC, a message, or a field with a new number.
- Adding an enum value. A receiver treats a value it does not know as unspecified, and each enum says what unspecified means. Those meanings fail safe:
  - An unspecified or unknown `ChangeClass` counts as `Disruptive`, the most disruptive class, so a class a later version adds can never skip a rollout gate. `ChangeClass.FailSafe` applies this rule.
  - A health rule with an unspecified or unknown `HealthSubject` makes its element count as not healthy, so a check never passes by skipping a rule it cannot judge. `HealthSubject.Known` reports whether a subject is defined.
- Adding a transport. It needs a new tag value and a new `Payload` body field. A client that does not know the transport refuses its payloads with an error naming it. A provider declares the transport in `Declaration.transports` and uses it only for platforms that declare it.
- Adding an exported Go helper.
- Rewording comments without changing what they mean.

The number and name of a removed field are kept in a `reserved` statement, so a later version can never reuse them by mistake.

## Semantics version

Each platform's declaration carries a semantics version, an opaque string the provider picks. comet compares it for equality only. A version such as `1.4.0` reads well in a `Platform`, but comet orders nothing by it.

A provider changes a platform's semantics version whenever, for the same input, it returns different output. That covers:

- different `Compile`, `Import` or `Normalize` output;
- a different declaration: coverage, ownable paths, change classes, health rules, unused-port config, supported models, OS trains or transports.

A change that leaves every output byte the same, such as a refactor or a dependency bump, keeps the version.

A `Platform` pins one semantics version. The agent refuses a provider that reports a different one, so a new semantics version means a new `Platform` object and new revisions for its elements. Those revisions are staged and released like any other change, and stage as `NoChange` when only the provider's internals changed.

The two versions are independent:

- A new semantics version needs no contract change.
- A new contract version changes no provider's semantics version unless the provider's output changes with it.
