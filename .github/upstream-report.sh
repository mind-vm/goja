#!/bin/bash
# Pushes the merged branch and opens or updates the issue that tells of it.
set -euo pipefail
body=report.md
{
  if grep -qiE 'security|GHSA-|out-of-bounds|overflow' new.txt; then
    echo "**Some of it may be a security fix, see the marked lines.**"
    echo
  fi
  echo "New in the original ($(wc -l <new.txt | tr -d ' ') commits, newest first, at most 200):"
  echo
  echo '```'
  head -200 new.txt | sed -E 's/^(.*([Ss]ecurity|GHSA-|out-of-bounds|overflow).*)$/!! \1/'
  echo '```'
} >"$body"

title="Update from the original"
issue() {
  { echo "$1"; [ -f failed.md ] && cat failed.md; echo; cat "$body"; } >issue.md
  old=$(gh issue list --state open --limit 100 --json number,title -q "[.[]|select(.title==\"$title\")][0].number // empty")
  if [ -n "$old" ]; then gh issue edit "$old" --body-file issue.md; else gh issue create --title "$title" --body-file issue.md; fi
}

if [ "$STATE" = conflict ]; then
  issue "**It has to be merged by hand.** Conflicts in: $(paste -sd' ' conflicts.txt)"
  exit
fi
if [ "$TESTS" = success ]; then
  result="Merged into the branch \`$BRANCH\`. All tests passed, attack scripts included."
else
  result="Merged into the branch \`$BRANCH\`, but **tests failed**."
  { echo; echo '```'; grep -E -- '--- FAIL|^FAIL|died|_test.go:[0-9]+:|^#|\.go:[0-9]+:[0-9]+:' test.log | cut -c1-300 | head -60 || true; echo '```'; } >failed.md
fi
# A change to a workflow file in the original can make this token's push fail.
if ! git push -q --force origin "$BRANCH"; then
  issue "$result The branch could not be pushed, so the merge has to be repeated by hand: \`.github/upstream.sh\`."
  exit
fi
issue "$result

Open a pull request: https://github.com/$GH_REPO/compare/main...$BRANCH?expand=1"
[ "$TESTS" = success ]
