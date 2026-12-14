#!/usr/bin/env bash
set -euo pipefail

tag="$1"
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || {
  echo "Invalid release tag: $tag" >&2
  exit 1
}

notes=$(awk -v heading="## $tag" '
  $0 == heading { found = 1; next }
  /^## / && found { exit }
  found { print }
' CHANGELOG.md)

if [[ -z "${notes//[[:space:]]/}" ]]; then
  echo "No release notes found for $tag in CHANGELOG.md." >&2
  exit 1
fi

if [[ "$tag" == v1.0.0 ]]; then
  # Publication is the last roadmap item. The checks below are its prerequisites.
  awk '
    /^### 支付验收$/ { section = "payment"; next }
    /^### 发布前验收$/ { section = "release"; next }
    /^#/ { section = ""; next }
    section && /^- \[[ xX]\]/ {
      count[section]++
      if (/^- \[ \]/) {
        print "Outstanding v1.0 acceptance item: " $0 > "/dev/stderr"
        pending = 1
      }
    }
    END {
      if (!count["payment"] || !count["release"]) {
        print "The v1.0 payment and pre-release checklists must contain acceptance items." > "/dev/stderr"
        exit 1
      }
      if (pending) exit 1
    }
  ' docs/roadmap/v1.0.md
fi

printf '%s\n' "$notes"
