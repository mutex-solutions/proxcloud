#!/usr/bin/env bash
# tagged_tests.sh PICK DROP DIR...: the pattern for `go test -run` of every test of these packages that is behind the build
# tag `integration` alone, its name matching PICK and not DROP (extended regular expressions). The names come from the
# files, so a new test runs without a list to add it to, and the tests without the tag, which go-test runs, do not run twice.
# TestMain is no test: it is left out.
set -euo pipefail
pick=$1 drop=$2; shift 2
files=$(for dir in "$@"; do grep -l '^//go:build integration$' "$dir"/*_test.go; done)
names=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*/\1/p' $files | { grep -E -- "$pick" || true; } | { grep -vE -- "${drop:-^$}" || true; } | { grep -vx TestMain || true; } | sort -u)
[ -n "$names" ] || { echo "tagged_tests.sh: no test matches $pick without $drop in $*" >&2; exit 1; }
echo "^(${names//$'\n'/|})\$"
