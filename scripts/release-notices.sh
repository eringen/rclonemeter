#!/usr/bin/env bash
# Run from the repository root on the Linux builder.
set -euo pipefail
export CGO_ENABLED=0

printf 'rclonemeter\n\n'
cat LICENSE
printf '\nTalkDOM\n\n'
cat web/talkdom/LICENSE
printf '\nGo standard library (%s)\n\n' "$(go env GOVERSION)"
cat "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS"

# Include modules selected by platform-specific build constraints.
for os in darwin linux windows; do
  for arch in amd64 arm64; do
    GOOS="$os" GOARCH="$arch" go list -mod=readonly -deps \
      -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' .
  done
done | LC_ALL=C sort -u | while read -r module version dir; do
  [[ -n "$module" ]] || continue
  printf '\n%s %s\n\n' "$module" "$version"
  cat "$dir"/LICENSE*
done
