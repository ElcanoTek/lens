#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
#
# release-layout.sh COMMIT: the layout the commit's tree declares, for the
# "layout" key of the release.json that release.yml signs. It prints 2 only
# when COMMIT's deploy/layout is a regular file (not a link) that says 2, and
# nothing otherwise, so a commit from before the release folders (released by
# hand, say) is never labelled layout 2: a box with release folders refuses
# its signed release.json (lens_release_layout_ok in scripts/lib/release.sh).
# Read from git objects, never from a checkout, so the workflow's trusted
# default-branch checkout answers for the commit it publishes.
set -euo pipefail

commit="${1:-}"
[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || { echo "usage: release-layout.sh <40-hex commit>" >&2; exit 2; }
git cat-file -e "${commit}^{commit}" || { echo "release-layout.sh: ${commit} is not a commit here" >&2; exit 2; }

# --full-tree: release.yml asks from dist/, and without it ls-tree takes
# the path (and prints it) relative to the working directory, finding no
# dist/deploy/layout. (<commit>:<path> below is from the root already.)
entry="$(git ls-tree --full-tree "$commit" -- deploy/layout)"
# "<mode> <type> <object>\t<path>": only a plain (or executable) file counts.
tab=$'\t'
re="^100(644|755) blob [0-9a-f]+${tab}deploy/layout\$"
[[ "$entry" =~ $re ]] || exit 0
(( $(git cat-file -s "${commit}:deploy/layout") <= 64 )) || exit 0
value="$(git cat-file blob "${commit}:deploy/layout")"
value="${value//[[:space:]]/}"
[[ "$value" == 2 ]] && echo 2
exit 0
