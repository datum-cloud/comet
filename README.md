# comet

This repository ships two command-line tools:

- [`comet`](#comet-cli) is the operator's CLI for network element configuration.
  It is at an early stage: it exports, imports, compares and shows elements,
  and the commands it will have are described in the [design](docs/design.md).
- [`comet-ssh`](#comet-ssh) runs CLI commands against network devices and
  collects their running configurations over SSH, using
  [scrapligo](https://github.com/scrapli/scrapligo).

Coming from `comet exec` or `comet config get`? See the
[migration note](docs/migration-comet-ssh.md).

The repository also holds the comet operator, a set of Kubernetes controllers
that are not implemented yet. See [Development](#development). The
[install guide](docs/install.md) covers installing the operator's core in a
cluster from the `comet-kustomize` bundle.

## Install

Download an archive for your platform (Linux or macOS, amd64 or arm64) from the
[releases page](https://github.com/datum-cloud/comet/releases) and put the
binary on your `PATH`. Each tool has its own archive, starting with the first
release after v0.1.0:

- `comet_<version>_<os>_<arch>.tar.gz` holds `comet`.
- `comet-ssh_<version>_<os>_<arch>.tar.gz` holds `comet-ssh`.

Or install with Go:

```sh
go install go.datum.net/comet/cmd/comet@latest
go install go.datum.net/comet/cmd/comet-ssh@latest
```

Or build from a checkout, which writes every binary under `cmd/` to `bin/`:

```sh
task build
```

Windows is not supported; use WSL.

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

Or check an archive's build provenance with the GitHub CLI:

```sh
gh attestation verify comet-ssh_<version>_linux_amd64.tar.gz --repo datum-cloud/comet
```

## comet CLI

`comet` prints its version with `--version`. Its commands are
`comet element export`, `comet element import`, `comet element diff` and
`comet element show`. If you run `comet exec` or `comet config`, it exits with
status 1 and an error naming the `comet-ssh` command to use instead.

`comet element` commands read the cluster that your kubeconfig names
(`$KUBECONFIG`, then `~/.kube/config`). `--context` chooses a context other
than the current one, and `--namespace`/`-n` a namespace other than the
context's.

### Exporting an inventory for comet-ssh

`comet element export` writes the namespace's network elements as an
[inventory file](#inventory) for `comet-ssh`:

```sh
comet element export --namespace network -o inventory.yaml
comet-ssh exec -i inventory.yaml -l site-a -c "show version"
```

It writes one device per `NetworkElement` whose `Ready` condition is true and
whose lifecycle is not `Retired`, ordered by name:

| Inventory key | Taken from |
|---|---|
| `name` | The element's name |
| `host` | The first resolved management address, `status.resolved.gnmi.addresses` |
| `platform` | The name of the element's `Platform`, `status.resolved.platformRef.name` |
| `groups` | The site, role and failure domain, leaving out any that is unset |

The platforms file of `comet-ssh` must define a platform under each exported
name. No port, username, key or transport is written: `comet-ssh` takes those
from its flags and your SSH configuration.

Without `--output`/`-o` the inventory goes to standard output. With it, the
file is written with mode 0600 through a temporary file and a rename, so an
interrupted export leaves the earlier file as it was. When no element
qualifies, the command fails and writes nothing, so the last exported file
stays usable.

### Importing an element's config

`comet element import <element>` reads the config an element holds under its
`Platform`'s owned paths over gNMI and writes it as typed objects in YAML,
ready to commit to the deployment repo:

```sh
comet element import leaf-1 --namespace network --output-dir network/leaf-1
```

The [enrollment guide](docs/enrollment.md) puts the command in context: the
steps Baseline, import, Shadow and the first `NoChange` release, and importing
again to keep a hands-on change.

The command needs the [config file](#config-file) and runs the platform's
[provider on your machine](#providers-on-a-workstation). It writes what the
provider returns and filters nothing:

- One object for each definition, whether or not anything refers to it, and
  one `Interface` for each port whose config differs from the unused-port
  config.
- Each object has the element's namespace, the label
  `comet.datumapis.com/managed-by: deployment-repo` and no status.
- Objects are ordered by kind and then name, so two imports of the same config
  write the same bytes.

With `--output-dir`/`-o` each object goes to `<kind in lower case>-<name>.yaml`
in that directory, through a temporary file and a rename. A file of the same
name is replaced and every other file stays as it is. Without the flag the
objects are one multi-document stream on standard output.

If the provider cannot represent a leaf, the command prints each refused
leaf's path and reason on standard error, sorted by path, and exits with
status 1. It then creates no file and prints nothing on standard output.

`--address` and `--platform-file` reach an element that is not in the cluster
(with `--port`, `--tls-server-name` and `--serial` as needed). `--namespace` is
then required.

### Comparing an element with its committed revision

`comet element diff` shows how the config an element holds differs from the
revision that was last committed to it:

```sh
comet element diff leaf1 --namespace network
```

It reads the element's `ActivationJournal` and the `ConfigRevision` that
`spec.committed.revision` names. Then it [runs the platform's provider](#providers-on-a-workstation),
reads the config under the `Platform`'s owned paths over gNMI with the
credentials in the [config file](#config-file), and compares it with what the
revision renders to for the interfaces the element has now. It writes nothing
to the element or to the cluster.

It prints one line per leaf that differs, sorted by path. Nothing is left out,
unlike the difference in a `ConfigDeployment`'s status, which is cut to fit:

```
+ /interfaces/interface[name=eth2]/config/enabled: false
- /interfaces/interface[name=eth1]/config/description: (value withheld)
~ /interfaces/interface[name=eth1]/config/mtu: 9000 -> 1500
```

| Line | Meaning |
|---|---|
| `+` | The revision sets the leaf and the element does not hold it |
| `-` | The element holds the leaf and the revision does not set it |
| `~` | Both hold the leaf with different values, shown as the element's, then the revision's |

A value is shown only for a leaf that the revision sets. The value of any
other leaf is the element's alone and is printed as `(value withheld)`.

| Exit status | Meaning |
|---|---|
| 0 | Nothing differs. Nothing is printed |
| 1 | Something differs |
| 2 | The comparison could not be made. The error is on standard error |

The revision is rendered by the provider binary on your machine, not by the
one the agent calls. `comet` checks only that it declares the `Platform`'s
semantics version. A local build that renders differently under the same
version can show a difference where the agent sees none, or none where the
agent reports drift, so run the build the agent's provider was made from.

An element with nothing committed fails with status 2 before `comet` starts a
provider or connects to the element: one with no `ActivationJournal`, or whose
journal records no commit. So does one whose committed revision no longer
exists or no longer has the committed digest.

The command reaches the element by name only, so it takes no `--address`. It
checks the [element's identity](#element-identity) as every command that
reaches an element does, and takes `--serial` to name the serial an element
without `spec.serial` must report:

```sh
comet element diff leaf1 --namespace network --serial SN0001
```

### Showing an element

`comet element show` prints what the cluster holds about one element. It reads
the `NetworkElement` and the `ConfigDeployment` of the same name, starts no
provider and does not contact the element:

```sh
comet element show leaf1 --namespace network
```

```
Element network/leaf1
  Current revision:  leaf1-0a1b2c3d4e
  Conditions:
    TYPE            STATUS  REASON    MESSAGE
    IntentResolved  True    Resolved  -
    Ready           True    Resolved  -

Deployment
  Source:              Managed
  Candidate revision:  leaf1-0a1b2c3d4e
  Active revision:     leaf1-0a1b2c3d4e
  Recovery revision:   leaf1-5f6a7b8c9d
  Applied revision:    leaf1-0a1b2c3d4e
  Applied epoch:       4
  Staged revision:     leaf1-0a1b2c3d4e
  Staged class:        NoChange
  Drift detected:      2026-12-01T10:30:00Z
  Drift paths:
    /interfaces/interface[name=eth1]/config/mtu
  Conditions:
    TYPE     STATUS  REASON           MESSAGE
    Drifted  True    OutOfBandChange  -

Galactic sessions
  NEIGHBOR      NODE    PEER STATE   FABRIC REVISION
  leaf1-spine1  node-a  ESTABLISHED  fabric-0a1b2c
  leaf1-spine2  node-b  -            -
```

| Field | Taken from |
|---|---|
| Current revision | `NetworkElement.status.currentRevisionRef` |
| Source | `ConfigDeployment.spec.source` |
| Candidate, active and recovery revision | `spec.candidateRevisionRef`, `spec.activeRevisionRef` and `spec.recovery.targetRevisionRef` |
| Applied revision and epoch | `status.appliedRevision` and `status.appliedEpoch` |
| Staged revision and class | `status.staged.revision` and `status.staged.class` |
| Drift detected and paths | `status.drift.detectedAt` and `status.drift.paths`. The paths are listed only while the agent reports drift |

The Galactic sessions section lists the element's `BGPNeighbor` objects that
carry `status.galactic`, which only `comet-galactic` writes, one line each in
name order. It shows the neighbor's name, the Galactic node, the peer state and
the fabric revision at the other end, from `status.galactic.node`,
`status.galactic.peerState` and `status.galactic.fabricRevision`. A neighbor
with that status is listed even when all three fields are empty. The section is
left out when none of the element's neighbors carries the status, as it is on a
cluster without `comet-galactic`. `comet` reads only comet's own API here and
links no Galactic code.

A value that is not set is shown as `-`. An element with no `ConfigDeployment`
is shown as not enrolled. An element that does not exist is an error that
names it. The drift paths are the agent's report, which is cut to fit the
status. When it was cut, a line under the paths says so: run
`comet element diff` for every leaf.

### Config file

The commands that reach an element read a config file. `comet` looks for it in
this order and reads the first it finds:

1. The file `--config` names.
2. The file the `COMET_CONFIG` environment variable names.
3. `comet/config.yaml` under your user config directory: `~/.config` on Linux
   (or `$XDG_CONFIG_HOME`), `~/Library/Application Support` on macOS.

A file named by the flag or the variable must exist. The default file may be
missing. A key that is not listed here is an error.

```yaml
# Kubeconfig context for reaching an element by name, when --context is not
# given. Default: the current context.
context: site-1

# The provider binary to run for each provider name, as a Platform's
# spec.provider holds it.
providers:
  reference: /usr/local/bin/comet-provider-reference

# Your gNMI credentials.
gnmi:
  certificate: gnmi/client.crt   # PEM client certificate
  key: gnmi/client.key           # PEM private key
  caBundle: gnmi/ca.crt          # PEM CAs an element's certificate must chain to
  username: operator             # optional, sent with every call
  passwordFile: gnmi/password    # optional, needs username
```

| Key | Meaning |
| --- | --- |
| `context` | The kubeconfig context a command that reaches an element by name reads it from, unless `--context` is given. `comet element export` does not read the config file and takes `--context` only |
| `providers` | Maps a provider name to its binary. A value with a `/` is a path. A bare name is looked up on `PATH` |
| `gnmi.certificate`, `gnmi.key` | The client certificate `comet` presents to an element, and its key. Both are required to reach an element |
| `gnmi.caBundle` | The CAs an element's certificate must chain to. Required to reach an element. `comet` never uses the system roots |
| `gnmi.username` | Sent with every gNMI call, for an element that does not take the account from the certificate |
| `gnmi.passwordFile` | A file that holds the password for `gnmi.username`. One trailing line ending is not part of the password |

`comet` refuses a `gnmi.key` or `gnmi.passwordFile` that anyone but its owner
can read, and names the file. Make each private, for example with
`chmod 600`.

A relative path is relative to the config file's directory. `~` is not
expanded. The config file holds no secret itself: it names the files that do,
so keep the key and the password file readable by you alone.

**Issuing these credentials is not designed yet.** The
[design](docs/design.md#security) gives element credentials to the agent only,
and does not say how an operator gets a client certificate or an account for
the CLI. Until it does, you supply your own, and each element must accept them.

### Providers on a workstation

A command that reaches an element runs the element's platform provider on your
machine. It starts the binary that `providers` names for the `Platform`'s
`spec.provider`, with `--unix-socket` on a socket in a new directory only you
can read, and stops it and removes the directory when the command ends,
including on Ctrl-C or `SIGTERM`. A provider binary must accept that flag, as
`comet-provider-reference` does.

A `comet` that is killed (`SIGKILL`) cleans up nothing itself:

- On Linux the kernel kills the provider when `comet` dies.
- On macOS and other systems the provider keeps running until you end it.
- On Linux and macOS the next command that starts a provider removes the
  socket directory that was left behind, so nothing can reach a provider that
  is still running.

Before it connects to the element, `comet` compares the provider's declaration
for the `Platform`'s `spec.providerPlatform` with `spec.semanticsVersion`. It
refuses a provider that makes no such declaration or declares another version.

### Element identity

`comet` checks that the device that answers is the element you named:

- An element read from the cluster must report the serial in its
  `spec.serial`. `comet` refuses another serial and names both.
- An element read from the cluster without `spec.serial` is refused before
  `comet` starts a provider or connects to it, as the agent refuses it. Pass
  `--serial` to name the serial it must report. `comet` then compares that
  one.
- `--serial` for an element that has a `spec.serial` must name the same
  serial. `comet` refuses another one and names both.
- With `--address`, pass `--serial` to name the serial the element must
  report. Without it the serial is not checked.
- An element whose `spec.lifecycle` is `Retired` is refused before `comet`
  starts a provider or connects to it.

## comet-ssh

`comet-ssh` has no built-in device platforms: a [platforms file](#platforms)
you supply defines each network operating system and how to drive its CLI. It
drives the system OpenSSH client, so `ssh` must be on `PATH`.

### Authentication

Only SSH key authentication is supported. `comet-ssh` uses your ssh-agent and
default identities, or the key given with `--ssh-key` (or `ssh_key` in the
inventory). The key is passed to OpenSSH with `-i`, so a passphrase-protected
key works when it is loaded in ssh-agent; `comet-ssh` never reads it. Paths may
start with `~/`. A relative key or `--ssh-config` path, including `ssh_key` in
the inventory, is resolved against the current working directory, not the
inventory file's directory. A key or `--ssh-config` file that does not exist
stops the run before any device is contacted. Password prompts are disabled,
so a device that does not accept the key fails immediately instead of waiting.

Host keys are verified against `~/.ssh/known_hosts`, and a device with no entry
there fails to connect. Add entries before the first run, for example with
`ssh-keyscan -H 192.0.2.1 >> ~/.ssh/known_hosts`, after checking the
fingerprints. Pass `--insecure-ignore-host-key` only for lab devices; it
applies to every device in the run, and `comet-ssh` prints a warning naming
those devices to stderr before contacting any of them.

Without `--ssh-config`, OpenSSH reads the system client configuration,
`/etc/ssh/ssh_config` (and any files it includes, such as a system crypto
policy), and no other; if that file does not exist, no configuration file is
read, and if it exists but cannot be checked, for example because of
permissions, `comet-ssh` stops before contacting any device. Your
`~/.ssh/config` is not read unless you pass it with `--ssh-config
~/.ssh/config`; do that to use jump hosts or per-host settings. A file passed
with `--ssh-config` replaces the system configuration rather than adding to it.
Every `Include` in the system configuration, and in the files it includes, must
use an absolute path without tokens or environment variables; otherwise
`comet-ssh` stops before contacting any device, because OpenSSH would resolve
that path under `~/.ssh` and skip the system policy. Make the path absolute or
pass `--ssh-config`.
`BatchMode` and `StrictHostKeyChecking` are set with `-o` on the `ssh` command
line, which takes precedence over any configuration file.

The username comes from `--username`, then `COMET_USERNAME`, then `$USER`.

### Usage

Every run needs a [platforms file](#platforms), given with `--platforms` or
`COMET_PLATFORMS`. The examples below assume it is set:

```sh
export COMET_PLATFORMS=~/comet/platforms.yaml
```

Collect configurations from an inventory, one `<name>.cfg` file per device
(mode `0600`):

```sh
comet-ssh config get -i inventory.yaml -o ./configs
```

Collect one device's configuration to stdout:

```sh
comet-ssh config get --host 192.0.2.2 --platform switch-os
```

`--platform` and `--name` apply only to `--host`; with `--inventory`, set them
in the inventory.

Limit a run to some inventory devices with `--limit`/`-l`. It takes glob
patterns matched against device names and groups, comma-separated or repeated.
A device runs if its name or one of its groups matches any pattern, and a
pattern that matches no device is an error:

```sh
comet-ssh config get -i inventory.yaml -o ./configs -l 'rtr*'
comet-ssh exec -i inventory.yaml -l '*.lab1,tor1a.*' -c "show version"
comet-ssh exec -i inventory.yaml -l site-a -c "show version"
```

Run CLI commands on each device and print their output:

```sh
comet-ssh exec -i inventory.yaml -c "show version" -c "show interfaces terse"
```

`comet-ssh` does not check what each `-c` sends. Any command the device account
may run executes, including ones that change the configuration or reboot the
device, and a command containing a newline is sent as several lines. The
device's own authorization (AAA, login class or role) is what limits this, so
use a read-only account for collection.

Configurations are collected with each platform's `config_command` and kept in
the device's native format.

Devices run concurrently (`--workers`, default 10). A failure on one device
does not stop the others. Each failure is printed to stderr, with control
characters escaped (for example `\x1b`), and `comet-ssh` exits with status 1 if
any device failed. When a device rejects a command, the error names the
command and the device's error message, not the command's output. Command
output on stdout (`exec`, and `config get` without `-o`) is passed through
unchanged so it can be piped. Every device is validated before any is
contacted, so an inventory error stops the run without touching the network.

`--timeout` (default `60s`, minimum `1s`) applies to connecting and to each
command. Raise it for devices with very large configurations.

`comet-ssh` accepts at most 256 MiB of output from a device for each command,
and the same while connecting. A device that sends more fails with `device
output exceeded the per-command limit`, and the other devices continue. Running
configurations are far smaller; the limit stops a misbehaving device from
growing `comet-ssh`'s memory without bound. The limit applies per device, and
`comet-ssh` holds a device's output in more than one buffer, so peak memory per
device can be several times the limit, multiplied by `--workers`. Reduce
`--workers` when you run against devices you do not trust.

### Platforms

The platforms file defines every platform an inventory or `--platform` can
name. See [`examples/platforms.example.yaml`](examples/platforms.example.yaml).
Each entry has a `name` and `ssh` settings:

- `scrapli_platform` names a platform definition built into scrapligo: a file
  name under `assets/platforms` in the scrapligo module `comet-ssh` is built
  with, without `.yaml`.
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
operation needs. A definition can only set options that tune how `comet-ssh`
reads the device: `port`, `prompt-pattern`, `username-pattern`,
`password-pattern`, `passphrase-pattern`, `return-char`, `read-delay`,
`timeout-ops`, `read-size`, `transport-pty-height` and `transport-pty-width`.
Any other option is rejected, including `auth-strict-key`, `auth-bypass`,
`transport-type` and `transport-system-open-args`, so a definition cannot turn
off host key checking or replace OpenSSH.

### Inventory

See [`examples/inventory.example.yaml`](examples/inventory.example.yaml). `host` and `platform`
are required, and `platform` must name an entry in the platforms file; `name`
defaults to `host`. `port` (1-65535), `username`,
`ssh_key` and `transport` override the matching flags for that device.
`groups` is an optional list of names, such as a site or a role, that
`--limit` matches as well as the device's name. Unknown keys are rejected.
`comet element export` writes this file from the cluster's network elements
(see [comet CLI](#comet-cli)); a hand-written one works the same. With
`--output-dir`, every device name must be usable as a file name and unique
ignoring case, and the directory must be writable, or the run stops before any
device is contacted.

### Extending

Transports implement `driver.Session` in `internal/sshtool/driver` and
register a `driver.Factory` under a name from their package's `init`
function; `cmd/comet-ssh/main.go` imports each transport for that side
effect. The `--transport` flag and the inventory `transport` field select
one.

Supporting another operating system over SSH needs no code change: define it
in the platforms file.

## Development

`cmd/` holds six binaries: `comet` and `comet-ssh`, plus the operator's
`comet-controller`, `comet-agent`, `comet-galactic` and
`comet-inventory-fleet`. The operator binaries start a controller-runtime
manager. Only `comet-controller` and `comet-agent` have controllers so far. The
webhooks of `comet-controller` need a serving certificate and the
`--writer-identity` flags before it can start (see
[Admission](docs/design.md#admission)). It also needs `--leader-elect`, because
only one replica may run releases, and leader election needs a namespace, which
it takes from the pod it runs in. Its `--stuck-target-after` (default `10m`)
is how long a promoted target may wait for the agent to accept its epoch
before the release reports it stuck (see
[Running a release](docs/design.md#running-a-release)). `comet-agent` needs
`--site` and the TLS files for platform providers, `--provider-tls-cert`,
`--provider-tls-key` and `--provider-ca` (see
[Running providers](docs/design.md#running-providers)). It applies,
health-checks, commits and recovers the epochs it accepts, so it writes config
to elements. Three flags tune the health of a committed epoch (see
[Applying an epoch](docs/design.md#applying-an-epoch)): `--hold-down` (default
`30s`) is how long a failure must hold before `Ready` reports `Unhealthy`,
and `--flap-count` (default `3`, at least `2`) failures within `--flap-window`
(default `10m`) report it at once. A zero `--hold-down` or `--flap-window`
means the default, and a negative value or a `--flap-count` below 2 stops the
agent with exit code 2.
`comet-ssh`'s code lives in `internal/sshtool`, and lint rules keep it apart
from the rest of the module.

```sh
task ci         # lint, lint-fixtures, vuln, test, build
task generate   # regenerate deepcopy code and the manifests under config/
```

The tests need no devices. The `comet-ssh` driver tests replay recorded
sessions through scrapligo's file transport, against the example platform
definition.

## License

comet is licensed under the GNU Affero General Public License v3.0 or later.
See [LICENSE](LICENSE).
