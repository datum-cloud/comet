# Enrolling an element

This guide takes one element from its baseline config to comet-managed config
without changing what the element runs. The rules behind each step are in the
design, under [Enrolling an element](design.md#enrolling-an-element).

Enrollment has four steps:

1. [Baseline](#1-baseline): comet reads the element and writes nothing.
2. [Import](#2-import): `comet element import` turns the element's config into
   typed objects for the deployment repo.
3. [Shadow](#3-shadow): the agent compares the imported objects with the
   element and must report no change.
4. [The first release](#4-the-first-nochange-release): a release promotes that
   `NoChange` revision, and the element is managed.

Every step is a reviewed change in the deployment repo. None pushes config on
its own.

## Before you start

- The element has a `NetworkElement` whose `Ready` condition is true, with
  its serial recorded in `spec.serial`. The import refuses an element that
  reports another serial, so a different device at the same address is never
  imported. It also refuses an element with no `spec.serial`, unless you pass
  the serial it must report with `--serial`. The
  [README](../README.md#element-identity) has the rules.
- Its `Platform` is ready, and names the paths comet owns on the element in
  `spec.ownedPaths`.
- Your workstation has a [config file](../README.md#config-file) that names
  the provider binary for the `Platform`'s `spec.provider` and your gNMI
  credentials.

The examples use an element `leaf-1` in the namespace `network`.

## 1. Baseline

Commit an `Enrollment` named after the element, with `source: Baseline`:

```yaml
apiVersion: comet.datumapis.com/v1alpha1
kind: Enrollment
metadata:
  name: leaf-1
  namespace: network
  labels:
    comet.datumapis.com/managed-by: deployment-repo
spec:
  source: Baseline
  rolloutPolicyRef:
    name: rack-1
```

The controller creates the element's `ConfigDeployment` on `Baseline`. The
agent verifies the element's identity and its out-of-band management, and
subscribes to the owned paths. It sends no `Set`.

Every enrolled element in one failure domain names the same `RolloutPolicy`.

## 2. Import

Run the import from your workstation and write the objects into the
deployment repo:

```sh
comet element import leaf-1 --namespace network --output-dir network/leaf-1
```

The command reads the config under the `Platform`'s owned paths over gNMI. It
runs the platform's provider on your machine, which turns that config into
typed objects, and it writes what the provider returns:

- One object for each definition under an owned path, whether or not anything
  refers to it. A policy or a prefix set that no neighbor uses is imported
  too. Without it, the first release would delete it from the element.
- One `Interface` for each logical interface and for each physical port whose
  config differs from the platform's unused-port config. A port at the
  unused-port config gets no object.

Which kinds a platform can import is up to its provider: its declaration
lists every field it covers.

Each object has the element's namespace and the label
`comet.datumapis.com/managed-by: deployment-repo`, and no status. With
`--output-dir` each goes to the file `<kind in lower case>-<name>.yaml`.
Without it they are one YAML stream on standard output. Objects are ordered by
kind and then name, so importing the same config twice writes the same bytes.

The command replaces a file of the same name and leaves every other file in
the directory as it is. After a later import, check the directory for files of
objects that the element no longer holds.

### Refused leaves

A leaf that the provider cannot represent as typed config is refused. The
command prints each refused path with the provider's reason on standard error,
sorted by path, and exits with status 1:

```text
/interfaces/interface[name=eth3]/config/loopback-mode: has no form in the typed config router-os covers
Error: the provider of platform router-os cannot represent 1 of the leaves that element leaf-1 holds; nothing written
```

It then writes nothing for the element: no file, and nothing on standard
output. Files already in the directory stay as they were. Objects without
those leaves would remove them from the element on the first release.

To go on, do one of these and import again:

- Remove the leaf from the element's baseline, if the element does not need
  it.
- Take the path out of the `Platform`'s owned paths, or add it to its
  never-owned paths, if something other than comet should keep it.
- Use a provider version that covers the leaf.

### An element that is not in the cluster

`--address` and `--platform-file` reach an element without reading a cluster.
`--namespace` is then required, because the objects are written for it. Pass
`--serial` with the serial the element must report:

```sh
comet element import leaf-1 --namespace network \
  --address 192.0.2.10 --serial SN0001 --platform-file platform.yaml \
  --output-dir network/leaf-1
```

## 3. Shadow

Commit the imported objects, and in the same or a later change set the
`Enrollment` to `source: Shadow`.

The controller resolves the objects into a `ConfigRevision` and makes it the
deployment's candidate. The agent stages it: it renders the revision, compares
the result with the element and reports the difference in the
`ConfigDeployment`'s `status.staged`. It applies nothing.

Enrollment needs that result to be `NoChange`:

```sh
kubectl get configdeployment leaf-1 -n network -o jsonpath='{.status.staged.class}'
```

If the class is anything else, `status.staged` holds the diff. A difference
means the objects and the element disagree, most often because the element
changed after the import. Import again and commit the result.

## 4. The first NoChange release

Set the `Enrollment` to `source: Managed`. The controller moves the deployment
to `Managed` only once the agent has staged the current candidate as
`NoChange`. Until then the `Enrollment` reports `Accepted=False` with the
reason `AwaitingNoChange`.

`Managed` alone sends nothing. Authorize a release that names the deployment
and its staged revision, as [Running a release](design.md#running-a-release)
describes. That first release promotes the `NoChange` revision. It leaves the
element's config as it was, and gives the element its first committed epoch,
which later releases roll back to.

Only after that release are real changes promoted. Remove definitions that the
import kept and nothing uses as ordinary reviewed changes.

## Keeping a hands-on change

An operator who must change an owned path by hand, for example during an
incident, keeps the change by importing again:

1. Set `paused: true` on the element's `Enrollment` and wait for Flux to apply
   it. Wait for any epoch in flight to commit or roll back.
2. Make the change on the element.
3. Delete the element's imported object files from its directory in the
   deployment repo, then run `comet element import` into that directory, as
   in [step 2](#2-import). The import never deletes a file, so without this a
   definition you removed by hand would stay in the repo. The diff of the
   repo is now the hands-on change as intent.
4. Have that change reviewed and merged. The intent in the repo now matches
   the element.
5. Remove `paused` from the `Enrollment` and wait for Flux to apply it. A
   release refuses a paused element, so this comes before the release. The
   agent stages the new candidate, which is `NoChange`.
6. Authorize the release of the change.

Without the import, the next release replaces the owned subtrees with the
intent in the repo, and the hands-on change is gone.

## Going back

Set `source: Baseline` with a `sourceHandoff` that names the baseline tag. The
agent stops writing, and the baseline is the source again the next time it is
loaded.
