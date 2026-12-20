# Moving from `comet` to `comet-ssh`

The SSH commands have moved from `comet` to a separate binary, `comet-ssh`.
The change ships in the first release after v0.1.0. `comet` is now the
operator's CLI (see the [design](design.md)).

## What changes

| Before | Now |
|---|---|
| `comet exec` | `comet-ssh exec` |
| `comet config get` | `comet-ssh config get` |

The old commands exit with status 1 and an error naming the new one, for
example:

```text
Error: "comet exec" has moved to "comet-ssh exec"
```

## What stays the same

Compared with `comet` in the build just before the move, the move changes
only the binary's name. `comet-ssh` keeps:

- every flag, its default and its short form;
- the `COMET_PLATFORMS` and `COMET_USERNAME` environment variables;
- the platforms file and inventory formats;
- output, exit status and the files `config get -o` writes.

## Coming from v0.1.0

More changed between v0.1.0 and the move than the name:

- v0.1.0 had platforms built in. `comet-ssh` has none: every run needs a
  platforms file, given with `--platforms` or `COMET_PLATFORMS`. Each value of
  the inventory's `platform` field and of `--platform` must match an entry in
  that file. See
  [Platforms](../README.md#platforms) in the README.
- Failure output escapes control characters, a rejected command reports the
  device's error message rather than the command's output, and each device may
  send at most 256 MiB per command. See [Usage](../README.md#usage).
- Without `--ssh-config`, OpenSSH reads the system client configuration. See
  [Authentication](../README.md#authentication).

The [releases page](https://github.com/datum-cloud/comet/releases) lists every
change.

## What to do

1. Install `comet-ssh`: download the
   `comet-ssh_<version>_<os>_<arch>.tar.gz` archive from the
   [releases page](https://github.com/datum-cloud/comet/releases), or run
   `go install go.datum.net/comet/cmd/comet-ssh@latest`.
2. If you used v0.1.0, write a platforms file and set `COMET_PLATFORMS` or pass
   `--platforms`.
3. Replace `comet exec` with `comet-ssh exec` and `comet config` with
   `comet-ssh config` in your scripts and jobs.

See the [README](../README.md#comet-ssh) for the full `comet-ssh` reference.
