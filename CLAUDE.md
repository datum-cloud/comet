# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

`comet` is a Go CLI that runs operational commands against network devices and collects their running configurations over SSH, via scrapligo. It has no built-in device platforms: an operator-supplied platforms file defines each one. `README.md` is the user-facing reference for flags, inventory format and authentication.

## Commands

```sh
task ci             # lint, lint-fixtures, vuln, test, build (run before committing)
task lint           # gofmt -l, go vet, golangci-lint (pinned in Taskfile.yml, configured in .golangci.yaml)
task lint-fixtures  # golangci-lint must report each lintfixture-tagged import-boundary violation under its depguard rule
task vuln           # govulncheck (pinned in Taskfile.yml)
task test           # go test -race ./...
task build          # writes bin/<name> for every ./cmd/* (comet, comet-ssh, comet-controller, comet-agent, comet-galactic, comet-inventory-fleet)
task generate       # controller-gen (pinned in Taskfile.yml): deepcopy for api/..., CRDs, RBAC and webhooks under config/
task notice         # regenerate NOTICE from the module graph (go-licenses, template .notice.tmpl)

go test -race ./internal/sshtool/cli -run TestLimit   # a single test
```

Tests need no devices or network access. Running the binary against real devices needs the system `ssh` on `PATH`.

The module is `go.datum.net/comet` and `go.mod` pins `toolchain go1.27.4`. `task lint` and `task vuln` run their tools with `go run` at the versions in `Taskfile.yml`, so they build with the module's toolchain; bump a tool by editing its version var there. gosec is off for `_test.go` files; a production `//nolint:gosec` needs the rule ID and a reason.

depguard rules in `.golangci.yaml` keep comet's parts apart: scrapligo and `internal/sshtool` only under `cmd/comet-ssh` and `internal/sshtool`, which imports no other comet package; Galactic modules and `internal/galactic` only under `cmd/comet-galactic`; Fleet modules and `internal/inventoryfleet` only under `cmd/comet-inventory-fleet`. The operator binaries (`comet-controller`, `comet-agent`, `comet-galactic`, `comet-inventory-fleet`) run a controller-runtime manager from `internal/manager` with no reconcilers yet, and every binary resolves its version through `internal/buildinfo`. `cmd/version_test.go` builds all six and checks `--version`; add a new binary to its list.

## CI and releases

- `.github/workflows/ci.yaml` runs lint, govulncheck, tests, a build for linux and darwin on amd64 and arm64, a NOTICE drift check (`task notice` must leave `NOTICE` unchanged; rerun it after any dependency change and commit the result), `goreleaser check`, and an unsigned snapshot release that builds the `comet` and `comet-ssh` archives, `checksums.txt` and an SBOM per archive, then lists `dist/`.
- `ci.yaml` also runs `task lint-fixtures` (job `Lint fixtures`) and a generated-code drift check (job `Generated code`: `task generate` must leave the tree unchanged, untracked files included; rerun it after changing `api/` or kubebuilder markers and commit the result).
- `.github/workflows/update-notice.yaml` regenerates `NOTICE` and commits it to non-`main` branches whose push changes `go.mod` or `go.sum` (for example Renovate's). That commit is made with `GITHUB_TOKEN`, so it does not trigger CI itself; push again or re-run CI on the branch.
- `.github/workflows/required-ci.yaml` reports `ci / Build and test`, the status check the datum-cloud organization ruleset requires on `main`. Don't rename its `ci` job.
- `.github/workflows/release.yaml` runs on `vX.Y.Z` tags that point at a commit on `main`. It reruns CI, then GoReleaser (`.goreleaser.yaml`) publishes lowercase-named archives, `checksums.txt` signed with cosign, per-archive SBOMs and build provenance attestations.
- Windows is not a supported platform: `github.com/creack/pty` has no Windows support, so the SSH transport cannot open a session there. It compiles, but keep it out of the build matrix and release config.
- Release builds set `main.version` at link time; `--version` falls back to the module version for `go install` builds and `dev` otherwise.

## Licensing

comet is AGPL-3.0-or-later. Every `.go` file starts with this header, followed by a blank line so it is not taken as the package doc comment:

```go
// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later
```

## Architecture

Three layers, wired together in `cmd/comet-ssh/main.go` (which also resolves the version passed to `cli.Execute`):

- **`internal/sshtool/driver`**: the transport-neutral contract. `Target` describes one device and how to reach it, including its resolved `Platform` (name plus per-transport settings; `SSHPlatform` holds a scrapligo built-in name or definition bytes and the config command); `Session` (`Open`, `Close`, `GetConfig`, `RunCommands`) is the connection. Transports register a `Factory` by name in a global registry from their package `init`, and `cmd/comet-ssh/main.go` blank-imports each transport package for that side effect. A `Factory` must validate the target and do **no network I/O**; this is what lets the CLI reject a bad inventory before contacting any device.
- **`internal/sshtool/driver/ssh`**: the only transport. `sshPlatform` turns the target's platform into scrapligo definition bytes: a built-in name must match `^[a-z0-9_]+$` and is read from scrapligo's embedded `assets` by comet, and the driver is always built from bytes, so scrapligo never resolves a string as a path or URL (its fallback would do an HTTP GET). `checkDefinition` rejects definitions scrapligo would panic on (undefined `previous-priv` or default level, invalid prompt pattern, missing default, a malformed open or close step) and any option outside the `definitionOptions` allowlist (so a definition cannot set `auth-strict-key`, which disables host key checking whatever its value, or `transport-type`), and `build` recovers any remaining scrapligo panic as an error; `Open` recovers a panic in the definition's open steps, and the CLI's `withSession` recovers any transport panic as that device's error; `newSession` builds the driver once so a bad definition fails validation. Sessions force `BatchMode=yes` (key/agent auth only, never a password prompt). The key file goes to OpenSSH as `-i` (never through scrapligo's key option, which reads and parses the key and rejects passphrase-protected ones); `newSession` only expands `~` and stats the key and `--ssh-config` files. Without `--ssh-config` it passes `-F /etc/ssh/ssh_config` when that is a regular file (`systemSSHConfig`; tests override it), falls back to no config only when it is missing, and fails the run on any other stat error (`regularFile`), because scrapligo's default `-F /dev/null` would skip the system config and the policy it includes; `~/.ssh/config` stays opt-in. With `-F` OpenSSH reads that file as a user config, so relative `Include` paths would resolve under `~/.ssh`; `checkSystemConfig` (`sshconfig.go`) walks every `Include` and rejects the run unless each path is absolute and literal. scrapligo passes the host as the first `ssh` argument, so `checkArg` rejects a host or username that starts with `-` or contains whitespace or control characters, and the timeout must be at least 1s because scrapligo truncates it to whole seconds. `TestOpenArgs` pins the argv passed to `ssh`, including strict host key checking by default. `RunCommands` reports a command the device rejected by the matched failure string only (`commandFailed`), never scrapligo's `OperationError`, whose message embeds the full output.
- **`internal/sshtool/inventory`**: YAML inventory loading with `KnownFields(true)`, so unknown keys are errors.
- **`internal/sshtool/platforms`**: loads the platforms file (`--platforms` or `COMET_PLATFORMS`), also with `KnownFields(true)`. Relative `scrapli_definition` paths resolve against the platforms file's directory, and definition files are read at load time; each must be a regular file of at most 1 MiB (`readDefinition`).
- **`internal/sshtool/cli`**: cobra commands (`config get`, `exec`). `globalOptions.targets()` resolves `--inventory` or `--host` into `[]driver.Target`, applying flags as defaults for fields a device leaves unset, then filters with `--limit` (`path.Match` globs; a pattern matching nothing is an error), then resolves each remaining target's platform name from the platforms file (`resolvePlatforms`). Commands call `targets()` once, then `newPlan` builds every session (the validation pass; `config get -o` also checks every name as a file name before it, and creates the output directory only after it), and the generic `run[T]` runs them with a `--workers` semaphore and returns results in target order. Per-device failures don't stop other devices; `reportFailures` prints them with control characters escaped (`escapeControls`; device and SSH errors can carry device-sent text) and turns any failure into exit status 1. `writeConfig` writes through a temp file and rename, so files always end up 0600 and an interrupted run never leaves a truncated config.

## Testing patterns

- CLI tests (`internal/sshtool/cli/cli_test.go`) inject a fake `newSession` through `globalOptions` and drive `newRootCommand` with captured stdout/stderr. The harness sets `COMET_PLATFORMS` to `internal/sshtool/cli/testdata/platforms.yaml` (platforms `router-os`, `switch-os`, `bad`) unless the test's env sets it. In the fake, a host starting with `fail` fails to `Open`, a host starting with `panic` panics in `Open`, a host starting with `garbled` fails `RunCommands` with an error holding control characters, and platform `bad` fails validation.
- SSH driver tests replay synthetic device sessions from `internal/sshtool/driver/ssh/testdata/*.txt` through scrapligo's `FileTransport` (passed as extra options to the unexported `newSession`), driven by `examples/platform-definition.example.yaml`, so the fixtures must follow its prompts and on-open commands. `internal/sshtool/platforms` tests load the example platforms file and inventory together.
- Code, fixtures, examples and docs name no network vendor or NOS; use generic platform names such as `router-os` and `switch-os`, and never add a scrapligo built-in name to the repository (`TestBuiltinPlatforms` iterates scrapligo's embedded files instead).

## Local files

`inventory.yaml`, `configs/` and `bin/` are gitignored and may contain real device data; never commit them. Use `examples/inventory.example.yaml`, `examples/platforms.example.yaml` and documentation-range addresses (`192.0.2.0/24`) in fixtures and docs.
