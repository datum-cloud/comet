# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

This repository holds two command-line tools, the comet operator and a reference platform provider:

- `comet` is the operator's CLI. It has no commands yet beyond `--version`, and `comet exec` and `comet config` exit with an error naming `comet-ssh`.
- `comet-ssh` runs operational commands against network devices and collects their running configurations over SSH, via scrapligo. It has no built-in device platforms: an operator-supplied platforms file defines each one.
- The operator binaries (`comet-controller`, `comet-agent`, `comet-galactic`, `comet-inventory-fleet`) start a controller-runtime manager. Only `comet-controller` registers reconcilers and webhooks so far: element bindings, `Platform` readiness and intent coverage.
- `comet-provider-reference` serves the reference platform provider, for tests and as an example for authors of providers. It is not in `.goreleaser.yaml`, so no release includes it.

`README.md` is the user-facing reference for both tools' flags, inventory format and authentication. `docs/design.md` is the operator's design (status: proposed). `docs/migration-comet-ssh.md` maps the old command names to the new ones.

## Commands

```sh
task ci             # lint, lint-fixtures, vuln, test, build (run before committing)
task lint           # gofmt -l, go vet, golangci-lint (pinned in Taskfile.yml, configured in .golangci.yaml)
task lint-fixtures  # golangci-lint must report each lintfixture-tagged import-boundary violation under its depguard rule
task vuln           # govulncheck (pinned in Taskfile.yml)
task test           # installs envtest binaries (task envtest), then go test -race ./... with KUBEBUILDER_ASSETS set
task build          # writes bin/<name> for every ./cmd/* (comet, comet-ssh, comet-controller, comet-agent, comet-galactic, comet-inventory-fleet, comet-provider-reference)
task generate       # controller-gen (pinned in Taskfile.yml): deepcopy for api/..., CRDs, RBAC and webhooks under config/; buf, protoc-gen-go and protoc-gen-go-grpc (pinned too): Go from pkg/**/*.proto; ygot: the reference provider's OpenConfig bindings
task notice         # regenerate NOTICE from the module graph (go-licenses, template .notice.tmpl)

go test -race ./internal/sshtool/cli -run TestLimit   # a single test
```

Tests need no devices. `task test` downloads the envtest kube-apiserver and etcd binaries into `bin/envtest` on first run; after that no test needs network access. Running `comet-ssh` against real devices needs the system `ssh` on `PATH`.

The module is `go.datum.net/comet` and `go.mod` pins `toolchain go1.27.5`. `task lint` and `task vuln` run their tools with `go run` at the versions in `Taskfile.yml`, so they build with the module's toolchain; bump a tool by editing its version var there. gosec is off for `_test.go` files; a production `//nolint:gosec` needs the rule ID and a reason.

## CI and releases

- `.github/workflows/ci.yaml` runs lint, govulncheck, tests, a build for linux and darwin on amd64 and arm64, a NOTICE drift check (`task notice` must leave `NOTICE` unchanged; rerun it after any dependency change and commit the result), `goreleaser check`, and an unsigned snapshot release that builds the `comet` and `comet-ssh` archives, `checksums.txt` and an SBOM per archive, then lists `dist/`.
- `ci.yaml` also runs `task lint-fixtures` (job `Lint fixtures`) and a generated-code drift check (job `Generated code`: `task generate` must leave the tree unchanged, untracked files included; rerun it after changing `api/`, kubebuilder markers or a `.proto` file and commit the result).
- `.github/workflows/update-notice.yaml` regenerates `NOTICE` and commits it to non-`main` branches whose push changes `go.mod` or `go.sum` (for example Renovate's). That commit is made with `GITHUB_TOKEN`, so it does not trigger CI itself; push again or re-run CI on the branch.
- `.github/workflows/required-ci.yaml` reports `ci / Build and test`, the status check the datum-cloud organization ruleset requires on `main`. Don't rename its `ci` job.
- `.github/workflows/release.yaml` runs on `vX.Y.Z` tags that point at a commit on `main`. It reruns CI, then GoReleaser (`.goreleaser.yaml`) publishes lowercase-named archives, `checksums.txt` signed with cosign, per-archive SBOMs and build provenance attestations.
- Windows is not a supported platform: `github.com/creack/pty` has no Windows support, so the SSH transport cannot open a session there. It compiles, but keep it out of the build matrix and release config.
- Each `cmd/*/main.go` declares `var version`, which release builds set at link time (`-X main.version` in `.goreleaser.yaml`), and passes it to `buildinfo.Version`. That returns the link-time value, else the module version for `go install` builds, else `dev`.

## Licensing

comet is AGPL-3.0-or-later. Every `.go` file starts with this header, followed by a blank line so it is not taken as the package doc comment:

```go
// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later
```

## Architecture

### Layout

- `cmd/`: one `main.go` per binary: `comet`, `comet-ssh`, `comet-controller`, `comet-agent`, `comet-galactic`, `comet-inventory-fleet`, `comet-provider-reference`. `cmd/version_test.go` builds all seven and checks `--version`; add a new binary to its list.
- `api/v1alpha1`: the operator's API group, `comet.datumapis.com/v1alpha1`. Each `*_types.go` file registers its kinds from its own `init()` with `SchemeBuilder.Register(func(*runtime.Scheme) error)`, so `groupversion_info.go` stays unchanged as kinds are added. `crd_names_test.go` checks every CRD in `config/crd/bases`: group `comet.datumapis.com`, namespaced, in the `comet` category, short names equal to `designShortNames` (the table in `docs/design.md#api`, which `TestDesignTableMatches` compares it with, so a kind change edits both), and no kind, plural, singular or short name listed in `testdata/reserved-names.yaml`, the names Galactic, network-services-operator and Fleet use, each source pinned to a commit. It fails if the package registers a kind but no CRDs load, so a moved CRD output path cannot switch the check off.
- `internal/testenv`: the shared envtest harness. `testenv.Start(t)` starts an API server with the CRDs in `config/crd/bases`, and with the option `testenv.WithWebhooks()` also the webhook manifests in `config/webhook`; the test must then serve them from a manager that uses `env.WebhookServer()`, because they fail closed. It is never an existing cluster whatever `USE_EXISTING_CLUSTER` says, and returns an `Env` whose `Client` uses a scheme with the built-in kinds and `api/v1alpha1`; `New`/`Stop` serve `TestMain`.
- `internal/manager`: `manager.Run`, shared by the four operator binaries. It parses the manager flags (`--metrics-bind-address`, `--health-probe-bind-address`, `--leader-elect`, `--version` and the zap logging flags) and runs a controller-runtime manager with health and readiness probes. Each binary passes `Setup` functions that register its reconcilers and webhooks.
- `internal/buildinfo`: version resolution for every binary.
- `pkg/provider/v1alpha1`: the platform provider contract, imported by providers in other repositories. `provider.proto` and the Go that `task generate-proto` generates from it (buf, with the gNMI protos at the `go.mod` version and `buf.gen.yaml`), plus `CanonicalJSON`, `Serve` (Unix socket, or TCP with mTLS only), and `Dial`/`NewClient`, whose `Client` refuses any response payload whose transport is not `gnmi`. `docs/provider-contract.md` holds its versioning and breaking-change rules; follow them when changing the proto or the helpers.
- `pkg/declaration`: reads a provider's declaration: path parsing and pattern matching, the never-owned conflict rule and the coverage check (`Uncovered`). Admission, the coverage reconcilers and `pkg/platformtest` share it, so they cannot disagree on what is covered. `docs/provider-contract.md#coverage` holds the coverage rule.
- `pkg/gnmitest`: an in-memory fake gNMI target on a localhost TLS listener, for tests in comet and provider repositories, so it imports nothing under `internal/`. It holds a schema-less JSON config tree, reports subscriptions per leaf (an update per changed leaf, a delete per removed one), serves identity leaves, implements the commit-confirmed extension on a test-supplied `k8s.io/utils/clock`, and injects faults (refused last operation, dropped connection before or after a `Set`, stalled subscriptions, out-of-band changes, a different serial). `SetRequests` records every `Set` received.
- `pkg/platformtest`: the provider conformance kit. `Run(t, client, fixtures, neverOwned)` runs eight checks as subtests named by the `Check*` constants (`ImportCompileParity`, `UncoveredFieldRefusal`, `NeverOwnedPathRefusal`, `NormalizeIdempotence`, `Determinism`, `SchemaRefusal`, `DeclarationConsistency`, `ImportRefusal`) against any `providerv1alpha1.ProviderClient`; `README.md` documents the fixture layout and how the kit reads paths, patterns and fields. Checks take the unexported `tb` interface, so `platformtest_test.go` records failures with a fake `*testing.T` and asserts that each broken variant of `pkg/platformtest/internal/testprovider` (a toy provider whose `Break` option breaks one check) fails exactly its check; `testdata/router-os` holds its fixtures.
- `internal/controller`: `comet-controller`'s reconcilers and webhooks; `Setup` registers them all. `resolve.go` holds the binding rules in `docs/design.md#network-element` as a pure function, and `networkelement.go` the reconciler that writes `status.resolved` and the `Ready` condition. `platform.go` sets a `Platform`'s `Ready` condition from its published declaration. `coverage.go` sets every intent object's `Covered` condition, with one reconciler per kind. `webhook.go` refuses a `Platform` whose owned and never-owned paths conflict, and intent that sets an uncovered field. Every reconciler patches status under an optimistic lock, because the agent and the Fleet sync write conditions in the same list.
- `internal/providers/reference`: the reference provider, platform `reference-os`, which speaks plain OpenConfig.
  - `openconfig/schema.go` is generated by `task generate-openconfig` (part of `task generate`) from the `openconfig/public` commit in `Taskfile.yml` and `yang/comet-reference-deviations.yang`, which removes every node no covered field uses. To support a node, delete its deviation and regenerate. `hack/stableschema` takes the parts of the generator's output that change from run to run out of it. The models are Apache-2.0 (`openconfig/LICENSE`).
  - `render.go` turns typed objects into leaves, and `tree.go` checks the leaves against the schema: types and ranges with ygot, mandatory leaves and leafrefs with its own code, because ygot does not check the first and does not name the path of the second. `leaves.go` splits element config into leaves by the same schema, for `Import` and `Normalize`.
  - `Import` renders what it read and refuses every leaf that does not come out the same. A field added to `render.go` needs its reader in `import.go`, a coverage entry in `declaration.go` and a `valid` fixture that sets it.
  - `TestConformance` runs `pkg/platformtest` on `testdata/conformance`. `testdata/declaration.golden.json` records `Describe`; `go test ./internal/providers/reference -run TestDescribe -update` rewrites it. A change to it, or to any output for the same input, needs a new `SemanticsVersion` (`docs/provider-contract.md`).
- `internal/agent`, `internal/gnmi`, `internal/galactic`, `internal/inventoryfleet`: package docs only, placeholders for the components in `docs/design.md`.
- `internal/sshtool`: everything `comet-ssh` runs (see [comet-ssh](#comet-ssh) below).
- `config/`: Kustomize manifests; `config/base` lists no resources yet. `task generate` writes deepcopy code next to the API types and the CRD, RBAC and webhook manifests under `config/` (output paths in `Taskfile.yml`); CI fails if it leaves the tree changed.

### Import rules

depguard rules in `.golangci.yaml` keep comet's parts apart. Each rule is `lax`: it denies only its deny list.

- `ssh-tool`: scrapligo and `internal/sshtool` are imported only under `cmd/comet-ssh` and `internal/sshtool`.
- `ssh-tool-inward`: `internal/sshtool` imports no comet package outside itself.
- `galactic`: Galactic modules and `internal/galactic` are imported only under `cmd/comet-galactic` and `internal/galactic`.
- `fleet`: Fleet modules and `internal/inventoryfleet` are imported only under `cmd/comet-inventory-fleet` and `internal/inventoryfleet`.
- `public`: nothing under `pkg/` imports `internal/`, so other modules can import it.

depguard checks direct imports only, which is why `ssh-tool`, `galactic` and `fleet` also deny the internal package that wraps their dependency. The fixtures under `internal/lintfixture`, `internal/sshtool/lintfixture` and `pkg/internal/lintfixture` break the rules on purpose behind the `lintfixture` build tag, so `task lint` skips them; `task lint-fixtures` runs depguard on them with that tag and fails unless each fixture is reported under its rule. Fixtures exist for `ssh-tool`, `ssh-tool-inward` and `public` only; `galactic` and `fleet` have none, because those modules are not in `go.mod` yet. When you add or change a rule, add a fixture that breaks it and list the fixture and rule name in the `lint-fixtures` task in `Taskfile.yml`.

### comet-ssh

Its packages are wired together in `cmd/comet-ssh/main.go` (which also resolves the version passed to `cli.Execute`):

- **`internal/sshtool/driver`**: the transport-neutral contract. `Target` describes one device and how to reach it, including its resolved `Platform` (name plus per-transport settings; `SSHPlatform` holds a scrapligo built-in name or definition bytes and the config command); `Session` (`Open`, `Close`, `GetConfig`, `RunCommands`) is the connection. Transports register a `Factory` by name in a global registry from their package `init`, and `cmd/comet-ssh/main.go` blank-imports each transport package for that side effect. A `Factory` must validate the target and do **no network I/O**; this is what lets the CLI reject a bad inventory before contacting any device.
- **`internal/sshtool/driver/ssh`**: the only transport. `sshPlatform` turns the target's platform into scrapligo definition bytes: a built-in name must match `^[a-z0-9_]+$` and is read from scrapligo's embedded `assets` by comet, and the driver is always built from bytes, so scrapligo never resolves a string as a path or URL (its fallback would do an HTTP GET). `checkDefinition` rejects definitions scrapligo would panic on (undefined `previous-priv` or default level, invalid prompt pattern, missing default, a malformed open or close step) and any option outside the `definitionOptions` allowlist (so a definition cannot set `auth-strict-key`, which disables host key checking whatever its value, or `transport-type`), and `build` recovers any remaining scrapligo panic as an error; `Open` recovers a panic in the definition's open steps, and the CLI's `withSession` recovers any transport panic as that device's error; `newSession` builds the driver once so a bad definition fails validation. Sessions force `BatchMode=yes` (key/agent auth only, never a password prompt). The key file goes to OpenSSH as `-i` (never through scrapligo's key option, which reads and parses the key and rejects passphrase-protected ones); `newSession` only expands `~` and stats the key and `--ssh-config` files. Without `--ssh-config` it passes `-F /etc/ssh/ssh_config` when that is a regular file (`systemSSHConfig`; tests override it), falls back to no config only when it is missing, and fails the run on any other stat error (`regularFile`), because scrapligo's default `-F /dev/null` would skip the system config and the policy it includes; `~/.ssh/config` stays opt-in. With `-F` OpenSSH reads that file as a user config, so relative `Include` paths would resolve under `~/.ssh`; `checkSystemConfig` (`sshconfig.go`) walks every `Include` and rejects the run unless each path is absolute and literal. scrapligo passes the host as the first `ssh` argument, so `checkArg` rejects a host or username that starts with `-` or contains whitespace or control characters, and the timeout must be at least 1s because scrapligo truncates it to whole seconds. `TestOpenArgs` pins the argv passed to `ssh`, including strict host key checking by default. `RunCommands` reports a command the device rejected by the matched failure string only (`commandFailed`), never scrapligo's `OperationError`, whose message embeds the full output.
- **`internal/sshtool/inventory`**: YAML inventory loading with `KnownFields(true)`, so unknown keys are errors.
- **`internal/sshtool/platforms`**: loads the platforms file (`--platforms` or `COMET_PLATFORMS`), also with `KnownFields(true)`. Relative `scrapli_definition` paths resolve against the platforms file's directory, and definition files are read at load time; each must be a regular file of at most 1 MiB (`readDefinition`).
- **`internal/sshtool/cli`**: cobra commands (`config get`, `exec`). `globalOptions.targets()` resolves `--inventory` or `--host` into `[]driver.Target`, applying flags as defaults for fields a device leaves unset, then filters with `--limit` (`path.Match` globs; a pattern matching nothing is an error), then resolves each remaining target's platform name from the platforms file (`resolvePlatforms`). Commands call `targets()` once, then `newPlan` builds every session (the validation pass; `config get -o` also checks every name as a file name before it, and creates the output directory only after it), and the generic `run[T]` runs them with a `--workers` semaphore and returns results in target order. Per-device failures don't stop other devices; `reportFailures` prints them with control characters escaped (`escapeControls`; device and SSH errors can carry device-sent text) and turns any failure into exit status 1. `writeConfig` writes through a temp file and rename, so files always end up 0600 and an interrupted run never leaves a truncated config.

## Testing patterns

- envtest: `Taskfile.yml` pins `ENVTEST_VERSION` (setup-envtest, kept at go.mod's controller-runtime version) and `ENVTEST_K8S_VERSION`; `task envtest` fails if `ENVTEST_VERSION` differs from go.mod's controller-runtime or the Kubernetes minor differs from `k8s.io/api`. Without `KUBEBUILDER_ASSETS`, `testenv.Start` skips the test, so plain `go test` (and the required `ci / Build and test` check, which runs it) skips envtest; `task test` also sets `COMET_REQUIRE_ENVTEST=1`, which turns that skip into a failure. The `ci.yaml` test job runs `task test`.
- CLI tests (`internal/sshtool/cli/cli_test.go`) inject a fake `newSession` through `globalOptions` and drive `newRootCommand` with captured stdout/stderr. The harness sets `COMET_PLATFORMS` to `internal/sshtool/cli/testdata/platforms.yaml` (platforms `router-os`, `switch-os`, `bad`) unless the test's env sets it. In the fake, a host starting with `fail` fails to `Open`, a host starting with `panic` panics in `Open`, a host starting with `garbled` fails `RunCommands` with an error holding control characters, and platform `bad` fails validation.
- SSH driver tests replay synthetic device sessions from `internal/sshtool/driver/ssh/testdata/*.txt` through scrapligo's `FileTransport` (passed as extra options to the unexported `newSession`), driven by `examples/platform-definition.example.yaml`, so the fixtures must follow its prompts and on-open commands. `internal/sshtool/platforms` tests load the example platforms file and inventory together.
- Code, fixtures, examples and docs name no network vendor or NOS; use generic platform names such as `router-os` and `switch-os`, and never add a scrapligo built-in name to the repository (`TestBuiltinPlatforms` iterates scrapligo's embedded files instead).
- Intent kinds (`api/v1alpha1`: `Interface`, `VLAN`, `BGPInstance`, `BGPNeighbor`, `BGPPeerGroup`, `PolicyDefinition`, `PrefixSet`, `CommunitySet`, `BGPNetwork`, `StaticRoute`): `intent_common_types.go` holds their shared types and `intentObjects()`, which its `init()` registers, and `intent_object.go` the `IntentObject` interface every kind implements. An object's own shape is validated by CEL and schema markers only; the one intent webhook checks platform coverage. `BGPInstance` must be named `<element>-<networkInstance>`, which keeps one per element. `TestIntentKinds` (`intent_envtest_test.go`, package `v1alpha1_test`) checks valid and refused objects and discovery against envtest; `TestIntentTypesCarryNoSecrets` fails on any intent field whose name or type has a word such as `secret`, `password`, `key` or `auth`; `TestGalacticFieldMapping` checks that every comet path in `docs/api/galactic-field-mapping.md` exists. A BGP field that means the same as a Galactic field takes its name and shape, and gets a row in that document.

## Local files

`inventory.yaml`, `configs/` and `bin/` are gitignored and may contain real device data; never commit them. Use `examples/inventory.example.yaml`, `examples/platforms.example.yaml` and documentation-range addresses (`192.0.2.0/24`) in fixtures and docs.
