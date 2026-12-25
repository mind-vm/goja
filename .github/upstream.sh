#!/bin/bash
# Merges the original's master into a new branch. Sets state to current (nothing
# new), merged or conflict, and leaves the new commits in new.txt.
set -euo pipefail
git config user.name "github-actions[bot]"
git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
git fetch -q --no-tags "${UPSTREAM:-https://github.com/dop251/goja}" master
new=$(git rev-parse FETCH_HEAD)
if git merge-base --is-ancestor "$new" HEAD; then
  echo "state=current" >>"$GITHUB_OUTPUT"
  echo "nothing new"
  exit
fi
git log --no-merges --format='%h %s' "HEAD..$new" >new.txt
cat new.txt
git switch -q -C "$BRANCH"
if ! git merge --no-commit --no-ff "$new"; then
  # The goja command is left out of this fork, and CI is our own.
  git rm -rqf --ignore-unmatch goja
  git checkout -q main -- .github go.mod go.sum
  if [ -n "$(git diff --name-only --diff-filter=U)" ]; then
    git diff --name-only --diff-filter=U >conflicts.txt
    cat conflicts.txt
    git merge --abort
    echo "state=conflict" >>"$GITHUB_OUTPUT"
    exit
  fi
fi
git rm -rqf --ignore-unmatch goja
git checkout -q main -- .github
# New files come with the original's module path.
{ git grep -l 'github.com/dop251/goja[/"]' -- '*.go' || true; } | xargs -r sed -i -E 's#github.com/dop251/goja([/"])#github.com/mind-vm/goja\1#g'
sed -i 's#^module .*#module github.com/mind-vm/goja#' go.mod
go mod tidy
gofmt -w $(git ls-files '*.go')
git add -A -- ':!new.txt'
git commit -q -m "Merge the original up to ${new:0:12}"
echo "state=merged" >>"$GITHUB_OUTPUT"
