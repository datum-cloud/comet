#!/usr/bin/env bash
set -euo pipefail

awk '
  function flush() {
    site = name == "comet-inventory-fleet" && kind ~ /^(ServiceAccount|Role|RoleBinding)$/
    if (kind != "Namespace" && !site && (name ~ /^comet-inventory-fleet/ || credentials)) {
      central++
      if (space != want) {
        printf "%s %s is in %s, want %s\n", kind, name, (space == "" ? "no namespace" : space), want
        wrong++
      }
    }
    kind = name = space = section = ""
    credentials = 0
  }
  BEGIN { want = "comet-fleet-sync" }
  /^---/ { flush(); next }
  /^[^ #]/ { section = $1 }
  /comet-inventory-fleet-credentials/ { credentials = 1 }
  /^kind:/ { kind = $2 }
  section == "metadata:" && /^  name:/ { name = $2 }
  section == "metadata:" && /^  namespace:/ { space = $2 }
  END {
    flush()
    if (!central) {
      print "the input holds no object of the central Fleet sync"
      exit 1
    }
    if (wrong) exit 1
    printf "ok: %d central objects, all in %s\n", central, want
  }'
