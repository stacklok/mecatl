#!/bin/sh

# The alias name is not proof of its target: compare containerd's canonical
# descriptor before reusing it. Never overwrite a conflicting retained alias.
pin_loaded() {
  tagged=$1
  images=$("$runtime" exec "${cluster}-control-plane" ctr -n k8s.io images ls) || return 1
  digest=$(printf '%s\n' "$images" | awk -v ref="$tagged" '$1 == ref && !found {print $3; found=1}')
  printf '%s\n' "$digest" | grep -Eq '^sha256:[0-9a-f]{64}$' || { echo "loaded image digest unavailable or invalid" >&2; return 1; }
  pinned="${tagged%:*}@${digest}"
  existing=$(printf '%s\n' "$images" | awk -v ref="$pinned" '$1 == ref && !found {print $3; found=1}')
  if [ -n "$existing" ]; then
    [ "$existing" = "$digest" ] || { echo "loaded image alias conflicts with canonical digest" >&2; return 1; }
  else
    "$runtime" exec "${cluster}-control-plane" ctr -n k8s.io images tag "$tagged" "$pinned" >/dev/null || return 1
  fi
  printf '%s\n' "$pinned"
}

# Pull a tagged digest pin by its digest alone and give it a local tag.
pull_pin() {
  base="${1%%:*}@${1##*@}"
  printf '%s\n' "$base" | grep -Eq '^[a-z0-9./-]+@sha256:[0-9a-f]{64}$' ||
    { echo "image pin unavailable: $1" >&2; return 1; }
  "$runtime" image inspect "$base" >/dev/null 2>&1 || "$runtime" pull "$base" >/dev/null || return 1
  "$runtime" tag "$base" "$2" || return 1
  printf '%s\n' "$base"
}

# Go templates run in the executor builder's pinned golang image.
pull_go_base() {
  pull_pin "$(sed -n 's/^ARG GO_IMAGE=//p' "$root/build/execution-executor/Dockerfile")" "$1"
}

# The default environment image operators copy.
pull_default_environment() {
  recipe="$root/deploy/execution-templates/recipes.example.yaml"
  pull_pin "$(sed -n 's/^ *image: //p' "$recipe")" "$1"
}
