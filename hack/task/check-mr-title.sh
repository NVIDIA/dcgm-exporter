#!/usr/bin/env bash
# Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.

# Check that a merge or pull request title is a Conventional Commits subject.
# A squash merge uses the title as the commit subject on the main branch. Run
# it through task lint:mr-title, which sets:
#
#   TITLE  the title to check

set -euo pipefail

# Conventional Commits types this repository uses.
readonly TYPES='build|chore|ci|docs|feat|fix|perf|refactor|revert|style|test'

# strip_draft prints title $1 without a leading draft marker, which is gone
# by the time the request merges.
strip_draft() {
    local title="$1" lower prefix

    lower="${title,,}"
    for prefix in 'draft:' '[draft]' '(draft)'; do
        if [[ "${lower}" == "${prefix}"* ]]; then
            title="${title:${#prefix}}"

            # Drop the blanks after the marker: the inner expansion is the
            # leading blanks, which the outer one removes.
            title="${title#"${title%%[![:space:]]*}"}"
            break
        fi
    done
    printf '%s\n' "${title}"
}

# main fails unless TITLE is <type>(<scope>)!: <summary> with an optional
# scope and breaking-change mark.
main() {
    if [[ "$#" -ne 0 ]]; then
        echo "usage: TITLE=<title> $(basename "$0")" >&2
        exit 2
    fi

    : "${TITLE:?TITLE is required}"
    local subject pattern
    subject="$(strip_draft "${TITLE}")"
    pattern="^(${TYPES})(\([^()[:space:]]+\))?!?: [^[:space:]]"

    if [[ "${subject}" =~ ${pattern} ]]; then
        echo "Title is a Conventional Commits subject: ${TITLE}"
        return
    fi

    cat >&2 <<EOF
ERROR: the title is not a Conventional Commits subject:
  ${TITLE}
Use <type>(<optional scope>): <summary>, where <type> is one of
${TYPES//|/, }. Add ! before the colon for a breaking change.
Example: fix(helm): mount the metrics file from the config map
EOF
    exit 1
}

main "$@"
