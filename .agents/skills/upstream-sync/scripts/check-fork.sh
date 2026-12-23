#!/usr/bin/env bash
set -euo pipefail
fork=${1:?provide fork revision}
target=${2:?provide upstream revision}
catalog=internal/registry/models/models.json
base=$(git merge-base "$fork" "$target")
tmp=$(mktemp -d)
trap 'rm -f "$tmp"/{base,fork,target}.json && rmdir "$tmp"' EXIT
git show "$base:$catalog" > "$tmp/base.json"
git show "$fork:$catalog" > "$tmp/fork.json"
git show "$target:$catalog" > "$tmp/target.json"
jq -e -s '
  . as [$base,$fork,$target,$merged] |
  [($fork | keys[]) as $k | select(($base | has($k) | not) and ($target | has($k) | not)) | $k] as $local |
  [($target | keys[]) as $k | select(($merged | has($k) | not) or
    (($target[$k] | length) > 0 and ($merged[$k] | length) == 0)) | $k] as $missing |
  [$local[] as $k | select($fork[$k] != $merged[$k]) | $k] as $changed |
  if ($missing + $changed | length) > 0 then error("Review upstream sections \($missing) and fork-only changes \($changed)")
  else {fork_only: $local, merged_sections: ($merged | length)} end
' "$tmp/base.json" "$tmp/fork.json" "$tmp/target.json" "$catalog"
catalog_url=https://raw.githubusercontent.com/rizxfrog/CLIProxyAPI-Plus/refs/heads/feature/dev/internal/registry/models/models.json
panel=rizxfrog/Cli-Proxy-API-Management-Center
check() {
  grep -Eq "$1" "$2" || { echo "Unexpected endpoint in $2" >&2; exit 1; }
}
sources=$(sed -n '/^var modelsURLs = /,/^}/p' internal/registry/model_updater.go)
if ! grep -Fq "$catalog_url" <<< "$sources" || grep -Fq 'router-for-me/models' <<< "$sources"; then
  echo "Unexpected general model catalog source" >&2
  exit 1
fi
check "^[[:space:]]*DefaultPanelGitHubRepository[[:space:]]*=[[:space:]]*\"https://github[.]com/$panel\"" internal/config/config_defaults.go
check "^[[:space:]]*defaultManagementReleaseURL[[:space:]]*=[[:space:]]*\"https://api[.]github[.]com/repos/$panel/releases/latest\"" internal/managementasset/updater.go
check "^[[:space:]]*panel-github-repository:[[:space:]]*\"?https://github[.]com/$panel\"?[[:space:]]*$" config.example.yaml
