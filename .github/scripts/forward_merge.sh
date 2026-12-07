#!/usr/bin/env bash
# The forward merge: the commits of a release branch go into main as ONE merge commit, made on a branch
# forward/vX.Y-<number> from origin/main (docs/ci-release.md, "Older release branches and the forward merge").
#
#   forward_merge.sh release/vX.Y <number> [--no-commit] [--continue] [--pr [--body=<file>]]
#   forward_merge.sh release/vX.Y --check <merge commit>
#
#   <number>     counts the forward merges of that release branch; it only names the branch. A branch name is used
#                once: a new attempt takes the next free number, and the script stops on one that exists
#   --no-commit  stop before the commit with the merged tree staged, also when Git reports no conflict, for a
#                resolution by hand where the text merged but the meaning did not
#   --continue   go on in the same checkout after a stop, once the resolution by hand is staged with `git add`
#   --pr         also push the branch forward/vX.Y-<number> and open the draft pull request into main
#   --body=FILE  with --pr: the text of FILE opens the pull request body; say there what was resolved by hand and why
#   --check      only run the checks below on an existing merge commit (after a change by hand, or in a review),
#                against origin/main and origin/release/vX.Y as they are now (main's side the first parent, the
#                release branch's the second); it fetches, and changes nothing in the checkout
#
# Run main's copy: start in a clean checkout of origin/main of this repository, with Go and Helm as
# `go test ./internal/platformlife` needs them and the Python of the tests under .github/scripts/tests (PyYAML).
# It never pushes to main and uses no force flag. The landing is a fast-forward push of the reviewed merge commit,
# by hand, never the merge button: a squash loses the lineage, and the tag gate goes on refusing.
set -euo pipefail

f=deploy/platform/platform-bom.yaml g=internal/platformlife/testdata
# GitHub closes an issue when a commit whose message has one of these before the issue reaches main.
closing='\b(close[sd]?|fix(e[sd])?|resolve[sd]?):?[[:blank:]]+(([[:alnum:]_.-]+/[[:alnum:]_.-]+)?#|https://github\.com/[[:alnum:]_.-]+/[[:alnum:]_.-]+/issues/)[0-9]+'

stop() { echo "forward_merge: $*" >&2; exit 1; }
usage() {
  echo "usage: forward_merge.sh release/vX.Y <number> [--no-commit] [--continue] [--pr [--body=<file>]]" >&2
  echo "       forward_merge.sh release/vX.Y --check <merge commit>" >&2
  exit 2
}

is_on() { git merge-base --is-ancestor "$1" "$2"; }

# The checks of the merge commit $1 of main at $2 and the release branch $line (the caller's) at $3: each must print
# nothing. The output is assigned first, so a command that fails stops the script. $2 and $3 are commits read once,
# not names: the branches may move on while the merge is checked.
checks() {
  local m=$1 ours=$2 their=$3 out
  empty() { test -z "$2" || stop "$1:"$'\n'"$2"; }
  # The direction: main's side is the first parent, the release branch's the second, as the script merges; the checks
  # below read the first parent as main. A first parent on main is not enough: once a forward merge has landed, the
  # tip of the release branch is on main too, and a merge of main into the release branch (first parent the release
  # branch, second main) would pass, even land as a fast-forward of main with the branch's release value. So the
  # first parent must be on main and not on the release branch, and the second on the release branch. A release
  # branch never takes main's commits (release-base-check), so the tip of main is on it only at the cut, before main's
  # first own commit; then there is no release value of main to keep, and the check refuses.
  ! git rev-parse --verify --quiet "$m^3" > /dev/null || stop "$m has more than two parents"
  is_on "$m^1" "$ours" || stop "the first parent of $m is not on origin/main"
  ! is_on "$m^1" "$their" || stop "the first parent of $m is on origin/$line: the merge goes the wrong way (main into $line)"
  is_on "$m^2" "$their" || stop "the second parent of $m is not on origin/$line"
  out=$(git log --oneline "$m..$their")
  empty "the merge commit lacks commits of $line" "$out"
  out=$(git diff "$m^1" "$m" -- "$f")
  empty "the merge moved main's release value" "$(grep '^[-+]release:' <<< "$out" || true)"
  out=$(git diff --stat "$m" "$their" -- deploy/platform/previous "$g/previous")
  empty "the previous BOMs or their goldens differ from those of $line" "$out"
  out=$(git log --format=%B "$m^1..$m")
  empty "a message main would take closes an issue when it reaches main (a closing word before the number)" \
    "$(grep -i -E "$closing" <<< "$out" || true)"
}

# One function, called on the last line: the switch and the merge may replace this file while it runs.
main() {
  local line=${1:-} n=${2:-} resume="" hold="" pr="" body="" notes="" flag
  [[ $line =~ ^release/v[0-9]+\.[0-9]+$ ]] || usage
  if [ "$n" = --check ]; then
    [ $# -eq 3 ] || usage
    local m ours their
    cd "$(git rev-parse --show-toplevel)"
    git fetch origin
    m=$(git rev-parse --verify --quiet "$3^{commit}") || stop "$3 is not a commit"
    git rev-parse --verify --quiet "$m^2" > /dev/null || stop "$m is not a merge commit"
    # The two branches, read once after the fetch: every check judges these commits.
    ours=$(git rev-parse --verify --quiet "refs/remotes/origin/main^{commit}") || stop "origin/main does not exist"
    their=$(git rev-parse --verify --quiet "refs/remotes/origin/$line^{commit}") || stop "origin/$line does not exist"
    checks "$m" "$ours" "$their"
    echo "forward_merge: the checks of $m pass against origin/main at $ours and origin/$line at $their"
    return 0
  fi
  [[ $n =~ ^[1-9][0-9]*$ ]] || usage
  shift 2
  for flag in "$@"; do
    case $flag in
      --no-commit) hold=1 ;;
      --continue) resume=1 ;;
      --pr) pr=1 ;;
      --body=?*) body=${flag#--body=} ;;
      *) usage ;;
    esac
  done
  if [ -n "$body" ]; then
    [ -n "$pr" ] || usage
    notes=$(cat -- "$body") || stop "$body cannot be read"
  fi
  local branch="forward/${line#release/}-$n" again="forward_merge.sh $line $n --continue"

  cd "$(git rev-parse --show-toplevel)"
  if [ -z "$resume" ]; then
    test -z "$(git status --porcelain)" || stop "this checkout has changes or untracked files: run it in a clean one"
    git fetch origin
    git rev-parse --verify --quiet "refs/remotes/origin/$line^{commit}" > /dev/null || stop "origin/$line does not exist"
    if [ -z "$(git rev-list -1 "refs/remotes/origin/main..refs/remotes/origin/$line")" ]; then
      echo "origin/main holds every commit of origin/$line: nothing to merge"
      return 0
    fi
    # The checks after the commit refuse a first parent that is on the release branch (see checks): stop before.
    ! is_on refs/remotes/origin/main "refs/remotes/origin/$line" ||
      stop "origin/main is on origin/$line: main has no commit of its own since the cut (its next release value first)"
    # A pushed branch is never rewritten, so a new attempt takes a new name.
    local next=$n
    while git rev-parse --verify --quiet "refs/heads/forward/${line#release/}-$next" > /dev/null ||
      git rev-parse --verify --quiet "refs/remotes/origin/forward/${line#release/}-$next" > /dev/null; do
      next=$((next + 1))
    done
    test "$next" = "$n" ||
      stop "$branch exists here or on origin: a new attempt takes the next free number: forward_merge.sh $line $next"
    git switch -c "$branch" --no-track refs/remotes/origin/main
    git merge --no-ff --no-commit "refs/remotes/origin/$line" || true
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
  # 4. A conflict of meaning: the text merged, but a test of one branch fails with the change of the other. The tests
  #    read the work tree, so it has to be what the commit takes: no change that is not staged, no untracked file.
  local loose
  loose=$(git diff --name-only && git ls-files --others --exclude-standard)
  test -z "$loose" ||
    stop "changes that are not staged or untracked files: 'git add' them or remove them, then run: $again"$'\n'"$loose"
  python3 -m unittest discover -q -s .github/scripts/tests ||
    stop "the tests under .github/scripts/tests fail on the merged tree: resolve it by hand, 'git add' it, then run: $again"
  if [ -n "$hold" ]; then
    echo "forward_merge: stopped before the commit, the merged tree staged: change what needs a hand, 'git add' it, then run: $again"
    return 0
  fi
  git commit -m "chore(release): merge $line into main"

  local m ours
  m=$(git rev-parse HEAD)
  ours=$(git rev-parse --verify --quiet "refs/remotes/origin/main^{commit}") || stop "origin/main does not exist"
  checks "$m" "$ours" "$their"
  echo "forward_merge: merge commit $m on $branch"
  echo "  parents: $(git rev-parse HEAD^1) (main), $their ($line)"
  echo "  review:  git show --remerge-diff $m   (all that was resolved by rule or by hand)"
  echo "           forward_merge.sh $line --check $m"
  if [ -n "$pr" ]; then
    local files diff
    files=$(git show --remerge-diff --format= --name-only "$m")
    diff=$(git show --remerge-diff --format= "$m")
    (( ${#diff} <= 50000 )) || diff="(longer than 50000 characters: run the command)"
    git push -u origin "$branch"
    timeout 120 gh pr create --draft --base main --head "$branch" --title "chore(release): merge $line into main" --body \
"${notes:+$notes

}One merge commit, \`$m\`: \`$line\` at \`$their\` into \`main\` at \`$(git rev-parse HEAD^1)\`.

Files where it differs from Git's own merge (the BOM's \`release:\` line and the goldens by rule, the rest by hand): ${files//$'\n'/, }

\`git show --remerge-diff $m\`:

~~~diff
${diff:-(empty)}
~~~

A draft on purpose: it lands as a fast-forward push of this commit after green checks and a review, never by the merge button (a squash loses the lineage).

Commits it carries:

$(git log --oneline --no-merges "HEAD^1..$their")"
  fi
  echo "  land, after green checks and a review, while origin/main is still the first parent:"
  echo "           git push origin $m:refs/heads/main"
}

main "$@"; exit
