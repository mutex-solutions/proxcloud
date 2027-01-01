#!/bin/sh
set -eu

d=${CODING_DIR:-/tmp/proxcloud-coding}
export HOME="${CODING_HOME:-/home/user}"
work=$HOME/work
command=$1
shift

as_user() {
    if [ "$(id -u)" = 0 ]; then
        runuser -u user -- "$@"
    else
        "$@"
    fi
}

finish() {
    (set -C; printf '%s\n' "$1" > "$d/exit.tmp")
    mv -T "$d/exit.tmp" "$d/exit"
}

check_commit() {
    [ "${#1}" = 40 ] || exit 1
    case $1 in *[!0-9a-f]*) exit 1 ;; esac
}

case $command in
    clone|apply|diff)
        export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
        export GIT_LFS_SKIP_SMUDGE=1 GIT_TERMINAL_PROMPT=0
        ;;
esac

case $command in
    clone)
        check_commit "$2"
        mkdir "$work"
        cd "$work"
        git init -q --template=
        auth=$({ printf 'x-access-token:'; head -c "$3"; } | base64 -w0)
        GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.https://github.com/.extraheader \
            GIT_CONFIG_VALUE_0="Authorization: Basic $auth" \
            git -c core.hooksPath=/dev/null -c http.followRedirects=false fetch -q \
                --no-auto-maintenance --no-tags --no-recurse-submodules --depth=50 -- "https://github.com/$1.git" "$2" \
                </dev/null >/dev/null 2>&1
        unset auth
        # Keep the base objects independent of the checkout, even if .git is removed.
        cp -R .git/objects "$d/objects"
        # Checkout as the owner: chown afterwards invalidates the index stat
        # data checked by git apply --index on a follow-up.
        if [ "$(id -u)" = 0 ]; then chown -R user:user "$work"; fi
        as_user git -c core.hooksPath=/dev/null checkout -q --detach "$2" --
        ;;
    apply)
        cd "$work"
        trap 'rm -f "$d/patch"' EXIT
        head -c "$1" | gzip -dc > "$d/patch" || exit 2
        if [ -s "$d/patch" ]; then
            as_user git -c core.hooksPath=/dev/null apply --index < "$d/patch" || exit 2
        fi
        ;;
    start)
        # Exclusive creation also covers simultaneous starts, not just retries.
        (set -C; : > "$d/events") 2>/dev/null || exit 4
        trap 'rm -f "$d/prompt"; finish 1' EXIT
        key=$(head -c "$2")
        test "${#key}" -eq "$2"
        (umask 077; head -c "$3" > "$d/prompt")
        test "$(wc -c < "$d/prompt")" -eq "$3"
        exec 3< "$d/prompt"
        rm "$d/prompt"
        variable=$1 minutes=$4
        shift 5
        # The key travels over a pipe, the prompt over the unlinked descriptor 3.
        # Neither runuser nor timeout receives the key in its environment.
        printf '%s\n' "$key" 2>/dev/null | setsid sh "$0" supervise "$variable" "$minutes" "$@" \
            > "$d/events" 2> "$d/errors" 4> "$d/pid" &
        trap - EXIT
        ;;
    supervise)
        trap 'finish "$?"' EXIT
        variable=$1 minutes=$2
        shift 2
        cd "$work"
        printf 'start\n' >> "$d/starts"
        # An asynchronous shell command inherits SIGINT ignored. Restore it
        # before timeout creates the group so the agent can handle a stop.
        as_user env --default-signal=INT timeout -s INT -k 30 "${minutes}m" \
            sh "$0" launch "$variable" "$@"
        ;;
    launch)
        # timeout is our parent and process group leader. The supervisor stays
        # outside this group to record the exit even after a forced kill.
        printf '%s\n' "$PPID" >&4
        exec 4>&-
        [ ! -e "$d/stop" ] || exit 130
        IFS= read -r key
        export "$1=$key"
        shift
        case $1 in
            claude) export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 ;;
            opencode) export OPENCODE_DISABLE_AUTOUPDATE=1 ;;
            dsh) export DSH_TELEMETRY_MODE=DISABLED DSH_PERMISSION_MODE=danger-full-access ;;
        esac
        exec "$@" <&3 3<&-
        ;;
    poll)
        if [ -f "$d/exit" ]; then
            printf 'exit %s\n' "$(head -c 4 "$d/exit")"
        elif [ -f "$d/events" ]; then
            printf 'running\n'
        else
            printf 'none\n'
        fi
        ;;
    stop)
        [ ! -e "$d/exit" ] || exit 0
        [ -e "$d/stop" ] || (set -C; : > "$d/stop")
        [ -s "$d/pid" ] || exit 0
        pid=$(head -c 16 "$d/pid")
        case $pid in ''|0*|1|*[!0-9]*) exit 1 ;; esac
        [ "$pid" -le 4194304 ] || exit 1 # Linux PID limit; never wrap into another group
        # GNU timeout also arms its 30-second kill timer on an external INT.
        kill -INT "-$pid" 2>/dev/null || [ -e "$d/exit" ]
        ;;
    events) tail -c 524288 "$d/events" ;;
    errors) tail -c 4096 "$d/errors" ;;
    diff)
        check_commit "$1"
        # No config, hooks, index or refs from the agent's repository.
        cd "$d"
        tmp=$(mktemp -d "$d/diff.XXXXXX")
        trap 'rm -rf "$tmp"' EXIT
        git init -q --bare --template= "$tmp/git"
        # Detect binary content even when the checkout forces or suppresses text diffs.
        mkdir -p "$tmp/git/info"
        printf '* !diff\n' > "$tmp/git/info/attributes"
        export GIT_DIR="$tmp/git" GIT_INDEX_FILE="$tmp/index" GIT_WORK_TREE="$work"
        export GIT_ALTERNATE_OBJECT_DIRECTORIES="$d/objects"
        git read-tree "$1"
        # A nested .git makes add stage a gitlink or fail on an unborn HEAD.
        # Set it aside in the sandbox unless it is a working submodule of the
        # base. Add also fails on a submodule whose Git directory is gone.
        find "$work" -name .git -prune -exec sh -ec '
            base=$1 state=$2
            shift 2
            for meta do
                dir=${meta%/.git}
                [ "$dir" != "$GIT_WORK_TREE" ] || continue
                entry=$(git --literal-pathspecs ls-tree "$base" -- "${dir#"$GIT_WORK_TREE"/}")
                case $entry in "160000 "*)
                    if git rev-parse --resolve-git-dir "$meta" >/dev/null 2>&1; then continue; fi ;;
                esac
                saved=$(mktemp -d "$state/nested.XXXXXX")
                mv "$meta" "$saved/"
            done
        ' sh "$1" "$d" {} +
        git -c core.hooksPath=/dev/null add -A
        # Bound the file even for a very large diff. Check git's status as
        # well as the size: a failed diff must never look like a small patch.
        code=0
        (ulimit -f 8193; git -c core.quotePath=false diff --cached --no-renames --no-color \
            --no-ext-diff --no-textconv --full-index "$1" --) > "$tmp/patch" || code=$?
        [ "$(wc -c < "$tmp/patch")" -le 4194304 ] || exit 3
        [ "$code" = 0 ] || exit "$code"
        gzip -nc "$tmp/patch" > "$tmp/packed"
        [ "$(wc -c < "$tmp/packed")" -le 786432 ] || exit 3
        base64 -w0 "$tmp/packed"
        ;;
    *) exit 1 ;;
esac
