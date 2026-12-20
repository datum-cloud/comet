# comet

`comet` runs CLI commands against network devices and collects their running
configurations over SSH, using [scrapligo](https://github.com/scrapli/scrapligo).
It has no built-in device platforms: a [platforms file](#platforms) you supply
defines each network operating system and how to drive its CLI.

## Install

Download the archive for your platform (Linux or macOS, amd64 or arm64) from
the [releases page](https://github.com/datum-cloud/comet/releases) and put the
`comet` binary on your `PATH`. Or build from a checkout:

```sh
task build   # writes bin/comet and bin/comet-ssh
```

`comet` drives the system OpenSSH client, so `ssh` must be on `PATH`. Windows
is not supported; use WSL.

### Verifying a release

Each release publishes `checksums.txt`, a Sigstore signature bundle for it,
an SBOM per archive, and GitHub build provenance attestations. To check a
download, verify the checksum file's signature, then the archive against it:

```sh
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/datum-cloud/comet/\.github/workflows/release\.yaml@refs/tags/v'
sha256sum --ignore-missing -c checksums.txt
```

Or check the archive's build provenance with the GitHub CLI:

```sh
gh attestation verify comet_<version>_linux_amd64.tar.gz --repo datum-cloud/comet
```

## Authentication

Only SSH key authentication is supported. `comet` uses your ssh-agent and
default identities, or the key given with `--ssh-key` (or `ssh_key` in the
inventory). The key is passed to OpenSSH with `-i`, so a passphrase-protected
key works when it is loaded in ssh-agent; `comet` never reads it. Paths may
start with `~/`. A relative key or `--ssh-config` path, including `ssh_key` in
the inventory, is resolved against the current working directory, not the
inventory file's directory. A key or `--ssh-config` file that does not exist
stops the run before any device is contacted. Password prompts are disabled,
so a device that does not accept the key fails immediately instead of waiting.

Host keys are verified against `~/.ssh/known_hosts`, and a device with no entry
there fails to connect. Add entries before the first run, for example with
`ssh-keyscan -H 192.0.2.1 >> ~/.ssh/known_hosts`, after checking the
fingerprints. Pass `--insecure-ignore-host-key` only for lab devices; it
applies to every device in the run, and `comet` prints a warning naming those
devices to stderr before contacting any of them.

Without `--ssh-config`, OpenSSH reads the system client configuration,
`/etc/ssh/ssh_config` (and any files it includes, such as a system crypto
policy), and no other; if that file does not exist, no configuration file is
read, and if it exists but cannot be checked, for example because of
permissions, `comet` stops before contacting any device. Your
`~/.ssh/config` is not read unless you pass it with `--ssh-config
~/.ssh/config`; do that to use jump hosts or per-host settings. A file passed
with `--ssh-config` replaces the system configuration rather than adding to it.
Every `Include` in the system configuration, and in the files it includes, must
use an absolute path without tokens or environment variables; otherwise `comet`
stops before contacting any device, because OpenSSH would resolve that path
under `~/.ssh` and skip the system policy. Make the path absolute or pass
`--ssh-config`.
`BatchMode` and `StrictHostKeyChecking` are set with `-o` on the `ssh` command
line, which takes precedence over any configuration file.

The username comes from `--username`, then `COMET_USERNAME`, then `$USER`.

## Usage

Every run needs a [platforms file](#platforms), given with `--platforms` or
`COMET_PLATFORMS`. The examples below assume it is set:

```sh
export COMET_PLATFORMS=~/comet/platforms.yaml
```

Collect configurations from an inventory, one `<name>.cfg` file per device
(mode `0600`):

```sh
comet config get -i inventory.yaml -o ./configs
```

Collect one device's configuration to stdout:

```sh
comet config get --host 192.0.2.2 --platform switch-os
```

`--platform` and `--name` apply only to `--host`; with `--inventory`, set them
in the inventory.

Limit a run to some inventory devices with `--limit`/`-l`. It takes glob
patterns matched against device names, comma-separated or repeated. A device
runs if it matches any pattern, and a pattern that matches no device is an
error:

```sh
comet config get -i inventory.yaml -o ./configs -l 'rtr*'
comet exec -i inventory.yaml -l '*.lab1,tor1a.*' -c "show version"
```

Run CLI commands on each device and print their output:

```sh
comet exec -i inventory.yaml -c "show version" -c "show interfaces terse"
```

`comet` does not check what each `-c` sends. Any command the device account
may run executes, including ones that change the configuration or reboot the
device, and a command containing a newline is sent as several lines. The
device's own authorization (AAA, login class or role) is what limits this, so
use a read-only account for collection.

Configurations are collected with each platform's `config_command` and kept in
the device's native format.

Devices run concurrently (`--workers`, default 10). A failure on one device
does not stop the others. Each failure is printed to stderr, with control
characters escaped (for example `\x1b`), and `comet` exits with status 1 if
any device failed. When a device rejects a command, the error names the
command and the device's error message, not the command's output. Command
output on stdout (`exec`, and `config get` without `-o`) is passed through
unchanged so it can be piped. Every device is validated before any is
contacted, so an inventory error stops the run without touching the network.

`--timeout` (default `60s`, minimum `1s`) applies to connecting and to each command. Raise it
for devices with very large configurations.

`comet` accepts at most 256 MiB of output from a device for each command, and
the same while connecting. A device that sends more fails with `device output
exceeded the per-command limit`, and the other devices continue. Running
configurations are far smaller; the limit stops a misbehaving device from
growing `comet`'s memory without bound. The limit applies per device, and
`comet` holds a device's output in more than one buffer, so peak memory per
device can be several times the limit, multiplied by `--workers`. Reduce
`--workers` when you run against devices you do not trust.

## Platforms

The platforms file defines every platform an inventory or `--platform` can
name. See [`examples/platforms.example.yaml`](examples/platforms.example.yaml).
Each entry has a `name` and `ssh` settings:

- `scrapli_platform` names a platform definition built into scrapligo: a file
  name under `assets/platforms` in the scrapligo module comet is built with,
  without `.yaml`.
- `scrapli_definition` is a path to a scrapligo platform definition file of
  your own, such as
  [`examples/platform-definition.example.yaml`](examples/platform-definition.example.yaml).
  A relative path is resolved against the platforms file's directory.
- `config_command` is the command that prints the running configuration.

Set exactly one of `scrapli_platform` and `scrapli_definition`. Unknown keys and
duplicate names are rejected. Every definition file the platforms file lists is
read when it loads, so each one must exist and be readable even when the run
does not use that platform. Definitions are read from local files only, never
fetched, and every platform a run uses is checked, including that scrapligo can
build a network driver from its definition, before any device is contacted. A
device that `--limit` leaves out does not need a defined platform.

A definition file must be a regular file of at most 1 MiB. Each step in its
`on-open`, `on-close`, `network-on-open` and `network-on-close` lists must
have a string `operation` that scrapligo knows, with the arguments that
operation needs. A definition can only set options that tune how `comet`
reads the device: `port`, `prompt-pattern`, `username-pattern`,
`password-pattern`, `passphrase-pattern`, `return-char`, `read-delay`,
`timeout-ops`, `read-size`, `transport-pty-height` and `transport-pty-width`.
Any other option is rejected, including `auth-strict-key`, `auth-bypass`,
`transport-type` and `transport-system-open-args`, so a definition cannot turn
off host key checking or replace OpenSSH.

## Inventory

See [`examples/inventory.example.yaml`](examples/inventory.example.yaml). `host` and `platform`
are required, and `platform` must name an entry in the platforms file; `name`
defaults to `host`. `port` (1-65535), `username`,
`ssh_key` and `transport` override the matching flags for that device. Unknown
keys are rejected. With `--output-dir`, every device name must be usable as a
file name and unique ignoring case, and the directory must be writable, or the
run stops before any device is contacted.

## Extending

Transports implement `driver.Session` in `internal/sshtool/driver` and
register a `driver.Factory` under a name from their package's `init`
function; `cmd/comet-ssh/main.go` imports each transport for that side
effect. The `--transport` flag and the inventory `transport` field select
one. NETCONF, eAPI or gNMI support is added the same way.

Supporting another operating system over SSH needs no code change: define it
in the platforms file.

## Development

```sh
task ci   # gofmt, go vet, golangci-lint, govulncheck, go test -race, build
```

The SSH driver tests replay recorded sessions through scrapligo's file
transport, against the example platform definition, so they need no devices.

## License

comet is licensed under the GNU Affero General Public License v3.0 or later.
See [LICENSE](LICENSE).
