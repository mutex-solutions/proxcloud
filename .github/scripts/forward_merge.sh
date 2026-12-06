#!/usr/bin/env bash
# The forward merge: the commits of a release branch go into main as ONE merge commit, made on a branch
# forward/vX.Y-<number> from origin/main (docs/ci-release.md, "Older release branches and the forward merge").
#
#   forward_merge.sh release/vX.Y <number> [--continue] [--pr]
#
#   <number>    counts the forward merges of that release branch; it only names the branch
#   --continue  go on in the same checkout after a conflict was resolved by hand and staged with `git add`
#   --pr        also push the branch forward/vX.Y-<number> and open the draft pull request into main
#
# Run it in a clean checkout of this repository, with Go and Helm as `go test ./internal/platformlife` needs them.
# It never pushes to main and uses no force flag. The landing is a fast-forward push of the reviewed merge commit,
# by hand, never the merge button: a squash loses the lineage, and the tag gate goes on refusing.
set -euo pipefail

stop() { echo "forward_merge: $*" >&2; exit 1; }
usage() { echo "usage: forward_merge.sh release/vX.Y <number> [--continue] [--pr]" >&2; exit 2; }

# One function, called on the last line: the switch and the merge may replace this file while it runs.
main() {
  local line=${1:-} n=${2:-} resume="" pr="" flag
  [[ $line =~ ^release/v[0-9]+\.[0-9]+$ && $n =~ ^[1-9][0-9]*$ ]] || usage
  shift 2
  for flag in "$@"; do
    case $flag in
      --continue) resume=1 ;;
      --pr) pr=1 ;;
      *) usage ;;
    esac
  done
  local branch="forward/${line#release/}-$n" again="forward_merge.sh $line $n --continue"
  local f=deploy/platform/platform-bom.yaml g=internal/platformlife/testdata

  cd "$(git rev-parse --show-toplevel)"
  if [ -z "$resume" ]; then
    test -z "$(git status --porcelain --untracked-files=no)" || stop "this checkout has changes: run it in a clean one"
    git fetch origin
    git rev-parse --verify --quiet "origin/$line^{commit}" > /dev/null || stop "origin/$line does not exist"
    if [ -z "$(git rev-list -1 "origin/main..origin/$line")" ]; then
      echo "origin/main holds every commit of origin/$line: nothing to merge"
      return 0
    fi
    git switch -c "$branch" --no-track origin/main
    git merge --no-ff --no-commit "origin/$line" || true
  else
    test "$(git branch --show-current)" = "$branch" || stop "--continue runs on the branch $branch"
  fi
  # The commit of the release branch this merge takes. The release branch may move on while the merge is checked:
  # every check below reads this commit, not the branch.
  local their
  their=$(git rev-parse --verify --quiet MERGE_HEAD) || stop "no merge is in progress in this checkout"

  # 1. The BOM. main's release value goes into all three sides, so the release line is no difference any more;
  #    then a plain three-way merge. What that cannot merge is a real conflict (a pin both branches moved): stop.
  local v
  v=$(git show "HEAD:$f" | awk '/^release:/{print $2; exit}')
  [[ $v =~ ^[0-9A-Za-z.+-]+$ ]] || stop "main's release value could not be read from $f"
  setv() { sed -i -E "s|^(release:[[:space:]]*)[^[:space:]]+|\1$v|" "$@"; }
  if [ -n "$(git ls-files -u -- "$f")" ]; then
    test -z "$resume" || stop "$f is still unmerged: resolve it, 'git add' it, then run: $again"
    local t s
    t=$(mktemp -d)
    for s in 1 2 3; do git show ":$s:$f" > "$t/$s"; done
    setv "$t/1" "$t/2" "$t/3"
    if ! git merge-file "$t/2" "$t/1" "$t/3"; then
      cp "$t/2" "$f"
      stop "real conflict in $f (a pin both branches moved): resolve it by hand, 'git add' it, then run: $again"
    fi
    cp "$t/2" "$f"
  fi
  setv "$f"
  git add "$f"  # also when Git merged the file in silence

  # 2. A conflict anywhere else is real and stops here. Only the goldens that carry the release label are resolved
  #    by rule.
  local u
  u=$(git diff --name-only --diff-filter=U | grep -v -E "^$g/[^/]+\.golden\.yaml$" || true)
  test -z "$u" || stop "real conflicts: resolve them by hand, 'git add' them, then run: $again"$'\n'"$u"

  # 3. Those goldens: main's where they conflict, then regenerated from the merged sources, never edited.
  git diff --name-only --diff-filter=U -- "$g" | xargs -r git checkout HEAD --
  go test ./internal/platformlife -update
  go test ./internal/platformlife
  git add "$g"
  test -z "$(git diff --name-only --diff-filter=U)" || stop "unmerged files are left"
  # A fragment whose entry a release of the branch already listed would be listed a second time on main.
  python3 .github/scripts/assemble_changelog.py check ||
    stop "the change log fragments of the merged tree fail the check: 'git rm' a fragment that a release already lists, then run: $again"
  git commit -m "chore(release): merge $line into main"

  # The checks: each must print nothing. The output is assigned first, so a command that fails stops the script.
  empty() { test -z "$2" || stop "$1:"$'\n'"$2"; }
  local out
  out=$(git log --oneline "HEAD..$their")
  empty "the merge commit lacks commits of $line" "$out"
  out=$(git diff HEAD^1 HEAD -- "$f")
  empty "the merge moved main's release value" "$(grep '^[-+]release:' <<< "$out" || true)"
  out=$(git diff --stat HEAD "$their" -- deploy/platform/previous "$g/previous")
  empty "the previous BOMs or their goldens differ from those of $line" "$out"

  local m
  m=$(git rev-parse HEAD)
  echo "forward_merge: merge commit $m on $branch"
  echo "  parents: $(git rev-parse HEAD^1) (main), $their ($line)"
  echo "  review:  git show --remerge-diff $m   (all that was resolved by rule or by hand)"
  if [ -n "$pr" ]; then
    git push -u origin "$branch"
    timeout 120 gh pr create --draft --base main --head "$branch" --title "chore(release): merge $line into main" --body \
"One merge commit, \`$m\`: \`$line\` at \`$their\` into \`main\` at \`$(git rev-parse HEAD^1)\`.

\`git show --remerge-diff $m\` shows all that was resolved by rule or by hand.

A draft on purpose: it lands as a fast-forward push of this commit after green checks and a review, never by the merge button (a squash loses the lineage).

Commits it carries:

$(git log --oneline --no-merges "HEAD^1..$their")"
  fi
  echo "  land, after green checks and a review, while origin/main is still the first parent:"
  echo "           git push origin $m:refs/heads/main"
}

main "$@"; exit
