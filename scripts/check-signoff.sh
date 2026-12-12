#!/usr/bin/env bash
# Fail when a commit in a range lacks a Signed-off-by line matching its author.
#
# Usage: scripts/check-signoff.sh <base> <head>
# Checks every commit reachable from <head> but not from <base>.
# Skipped: merge commits (more than one parent) and GitHub App bot authors
# (an email ending in "[bot]@users.noreply.github.com", such as dependabot or
# release-please), which cannot sign off.
# A trailer passes when its email is the author's or the committer's, compared
# case-insensitively; the name is not compared, so web-UI edits and a changed
# user.name do not fail a legitimate commit.
set -euo pipefail

if [ "$#" -ne 2 ]; then
    echo "Usage: $0 <base> <head>" >&2
    exit 2
fi
BASE="$1"
HEAD_REF="$2"

failed=0
checked=0
skipped=0

# %x1f separates fields, so names and subjects need no escaping.
while IFS=$'\x1f' read -r sha parents name email committer_email subject; do
    [ -n "$sha" ] || continue
    short="${sha:0:7}"

    # shellcheck disable=SC2086 # $parents is a space-separated list of shas
    set -- $parents
    if [ "$#" -gt 1 ]; then
        echo "skip  $short merge commit: $subject"
        skipped=$((skipped + 1))
        continue
    fi

    # %, CR and LF would be read as workflow-command escapes in the messages.
    subject="$(printf '%s' "$subject" | tr -d '%\r\n')"
    name="$(printf '%s' "$name" | tr -d '%\r\n')"

    lower_email="$(printf '%s' "$email" | tr '[:upper:]' '[:lower:]')"
    lower_committer="$(printf '%s' "$committer_email" | tr '[:upper:]' '[:lower:]')"
    case "$lower_email" in
        *"[bot]@users.noreply.github.com")
            echo "skip  $short bot author $name: $subject"
            skipped=$((skipped + 1))
            continue
            ;;
    esac

    checked=$((checked + 1))
    # Trailer lines of the commit message; only the <email> part is compared.
    if git show -s --format=%B "$sha" \
        | grep -E '^Signed-off-by: ' \
        | sed -E 's/^Signed-off-by: //; s/\r$//' \
        | awk -v want_email="$lower_email" -v want_committer="$lower_committer" '
            {
                line = $0
                if (match(line, /<[^>]*>[[:space:]]*$/)) {
                    e = tolower(substr(line, RSTART + 1, RLENGTH - 2))
                    sub(/>[[:space:]]*$/, "", e)
                    if (e == want_email || e == want_committer) { found = 1 }
                }
            }
            END { exit(found ? 0 : 1) }'; then
        echo "ok    $short $subject"
    else
        echo "::error title=Missing sign-off::Commit $short \"$subject\" has no 'Signed-off-by:' line with the author's ($email) or committer's ($committer_email) email. Fix: git rebase --signoff <base> (or git commit -s --amend for the last commit), then force-push."
        failed=$((failed + 1))
    fi
done < <(git log --reverse --format='%H%x1f%P%x1f%an%x1f%ae%x1f%ce%x1f%s' "$BASE..$HEAD_REF")

echo "checked $checked commit(s), skipped $skipped, failed $failed"
if [ "$failed" -ne 0 ]; then
    echo "Every commit needs a sign-off (git commit -s); see CONTRIBUTING.md." >&2
    exit 1
fi
