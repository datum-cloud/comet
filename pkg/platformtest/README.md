# platformtest

`platformtest` is the conformance kit every platform provider must pass (see [Testing without naming a vendor](../../docs/design.md#testing-without-naming-a-vendor)). A provider's repository calls it from a Go test with a client for the provider, a fixture directory and each platform's never-owned paths. It calls the provider only through the contract in [`pkg/provider/v1alpha1`](../provider/v1alpha1), so the provider can run in the test's process or as a binary on a Unix socket.

## Calling the kit

```go
package provider_test

import (
	"context"
	"net"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"go.datum.net/comet/pkg/platformtest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"

	"example.com/router-os-provider/provider"
)

func TestConformance(t *testing.T) {
	// Serve the provider in process.
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	providerv1alpha1.RegisterProviderServer(srv, provider.New())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	platformtest.Run(t, providerv1alpha1.NewClient(conn), "testdata/conformance", map[string][]*gnmi.Path{
		"router-os": platformtest.MustParsePaths(
			"/interfaces/interface[name=mgmt0]",
			"/network-instances/network-instance[name=mgmt]",
			"/system/aaa",
		),
	})
}
```

To test a built provider binary instead, start it on a Unix socket and pass the client from `providerv1alpha1.Dial("unix:///path/to/provider.sock", nil)`.

`Run` calls `Describe` once. It fails before any check unless the declared platforms, the platform directories under the fixture directory and the keys of the never-owned map are the same set, and each platform declares at least one OS train and has at least one never-owned path.

## Checks

Each check is a subtest named by a constant (`platformtest.Checks()` lists them). Under it, each declared platform and OS train is a subtest, and each fixture case one more: `go test -run 'TestConformance/SchemaRefusal/router-os/1.0'` runs one platform's schema cases.

| Check | Fixtures | Passes when |
|---|---|---|
| `ImportCompileParity` | `valid` | Each fixture imports with nothing refused. Compiling the imported resources gives replaces that, read as element config, `Normalize` to the same as the fixture and import back to the same resources |
| `UncoveredFieldRefusal` | `uncovered` | `Compile` renders no payload, and refuses every field outside the coverage by name |
| `NeverOwnedPathRefusal` | `never-owned`, `valid` | `Compile` refuses each `never-owned` case and renders no payload for it. Every refusal must be by a path at, under or above a never-owned path, so a refusal by field fails, whatever field or resource it names. No `valid` case's compiled config is at, under or above a never-owned path |
| `NormalizeIdempotence` | `valid`, `normalize` | `Normalize` of `Normalize` output is unchanged |
| `Determinism` | `valid`, `uncovered`, `never-owned`, `schema/*` | 32 calls each of `Describe`, and of `Import`, `Compile` and `Normalize` on each `valid` case, give the same bytes, with deterministic proto marshaling. So do 32 calls of `Compile` on each case it refuses |
| `SchemaRefusal` | `schema/*` | `Compile` renders no payload, and refuses each path the case lists by path |
| `DeclarationConsistency` | `valid`, `uncovered` | `valid` cases compile with nothing refused. Every declared coverage entry is set by at least one `valid` case, as `Import` reads it, in the subtest `coverage`. In an `uncovered` case every refusal is by name, and names a field the request sets outside the coverage. A refusal of an ancestor field fails if the resource sets a covered field under it. Every emitted path is at or under a declared ownable path, and every emitted leaf matches a change-class pattern at or above it. The declared transports include `gnmi` |
| `ImportRefusal` | `import-refusal` | `Import` refuses every leaf of the config at or under a path the case lists. Each such leaf comes back in `refused_leaves` from an update that carries a value, has a refusal by a path at or above it with a reason, and is in none of the returned resources: compiling them emits no leaf at or under it. A provider that drops the leaf instead would let a later replace over its owned subtree erase it on the element |

A check with no fixture cases fails, so a provider cannot pass by leaving a directory empty.

## Fixture layout

One directory per platform, named as the platform is declared:

```text
testdata/conformance/
  router-os/
    parameters.json                    optional
    valid/<case>.json                  at least one
    normalize/<case>.json              optional
    uncovered/<case>.json              at least one
    never-owned/<case>.json            at least one
    import-refusal/<case>.json         at least one
    schema/
      out-of-range/<case>.json         at least one
      missing-mandatory/<case>.json    at least one
      dangling-reference/<case>.json   at least one
```

Every case runs once for each OS train the platform declares. The case name is the file name without `.json`. Files are JSON, and unknown keys are errors.

### parameters.json

The `Platform.parameters` sent with every `Compile` for the platform, as one JSON value. The kit canonicalizes it.

```json
{"managementInterface": "mgmt0"}
```

### valid and normalize: element config

A list of updates, as the element holds its config under owned paths. The kit sends them to `Import` and `Normalize` as one notification, each value encoded as `JSON_IETF`.

```json
[
  {"path": "/interfaces/interface[name=eth0]", "value": {"name": "eth0", "config": {"name": "eth0", "mtu": 9000}}},
  {"path": "/routes/route[name=default]", "value": {"name": "default", "config": {"name": "default", "prefix": "198.51.100.0/24", "interface": "eth0"}}}
]
```

`valid` cases must be config the provider fully covers, and together they must set every field the declared coverage lists, so that parity tests each covered field. They drive the parity, determinism, never-owned and declaration checks. `normalize` cases add element config for the idempotence check only, such as config in an order or with defaults the element shows.

### uncovered and never-owned: typed resources

A list of whole typed objects. Each needs `apiVersion`, `kind` and `metadata.name`.

```json
[
  {"apiVersion": "comet.datumapis.com/v1alpha1", "kind": "Interface", "metadata": {"name": "eth1"}, "spec": {"mtu": 1500, "speed": "fast"}}
]
```

An `uncovered` case must set at least one field the coverage leaves out. A `never-owned` case holds config the provider would render under a never-owned path, such as an `Interface` for the management interface.

### import-refusal: element config and refused paths

Element config, in the form `valid` uses, holding leaves the provider cannot represent as typed config, and the paths `Import` must refuse. A path may name a leaf or a container. It covers every leaf of `config` at or under it, and must cover at least one.

```json
{
  "config": [
    {"path": "/interfaces/interface[name=eth0]", "value": {"name": "eth0", "config": {"name": "eth0", "mtu": 1500, "speed": "fast"}}},
    {"path": "/system/clock", "value": {"config": {"timezone": "UTC"}}}
  ],
  "refused": ["/interfaces/interface[name=eth0]/config/speed", "/system/clock"]
}
```

### schema: resources and refused paths

Resources whose rendered config the platform's schema refuses, and the paths `Compile` must refuse.

```json
{
  "resources": [
    {"apiVersion": "comet.datumapis.com/v1alpha1", "kind": "Interface", "metadata": {"name": "eth0"}, "spec": {"mtu": 70000}}
  ],
  "refused": ["/interfaces/interface[name=eth0]/config/mtu"]
}
```

## How the kit reads the contract

- **Paths** are written `[origin:]/elem[key=value]/elem`. A backslash escapes `/`, `[`, `]`, `=` or `\`. A path with no origin is an OpenConfig path, and a YANG module prefix on an element name (`openconfig-interfaces:interfaces`) is ignored when paths are compared. `platformtest.ParsePath` and `MustParsePaths` read this form. The parsing and matching live in `pkg/declaration`, which comet's admission checks use too.
- **Patterns.** In an ownable path, a change-class pattern or a never-owned path, an element named `*` or a key value `*` matches anything. A path is under a pattern when the pattern matches its first elements.
- **Fields** are JSON paths from the object's root, such as `spec.mtu`. Only fields under `spec` are checked against coverage. Array items are not indexed, so a leaf in an item of `spec.addresses` is `spec.addresses.ip`. A coverage entry `<Kind>.<path>` covers its field and every field under it. A refusal by name, `<Kind>/<name>.<path>`, refuses its field and every field under it.
- **The element reference.** `spec.networkElementRef` is never rendered, so it is not part of coverage. A declaration may list it, and no `valid` case has to set it. A provider may refuse it only for a kind it covers no other field of.
- **Emitted leaves.** The kit has no schema, so it finds the leaves of a `JSON` or `JSON_IETF` value by walking it: object members are elements, and each object in an array is a list entry keyed by its scalar members. A pattern that names a key matches an entry whose member of that name has the key's value.
- **Never owned.** A compiled path touches a never-owned path when one is at, under or above the other, since a replace above a never-owned path would overwrite it.

## The kit's own tests

[`internal/testprovider`](internal/testprovider) (`pkg/platformtest/internal/testprovider`) is a minimal provider with a toy schema. It passes every check, and each of its broken variants fails exactly one, by name. `testdata/router-os` holds its fixtures, an example of the layout above.
