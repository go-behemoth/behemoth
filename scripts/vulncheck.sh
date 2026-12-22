#!/usr/bin/env bash
#
# Scans the modules of the repository for known vulnerabilities.
#
#   scripts/vulncheck.sh [DIR...]
#
# Runs govulncheck on the module in each DIR, or on every module when none is
# given, one after another. The scan covers the tests of a module, its
# dependencies, and the standard library of the Go release that runs it.
#
# The script fails when the code of a module can reach a vulnerable function.
# A vulnerability in a package or a module that is required and not called is
# mentioned in the output and doesn't fail it. The script also fails when a
# module can't be scanned. It scans the remaining modules either way, and names
# every module that failed at the end. In a GitHub Actions job, the list is
# also in the job's summary.
#
# The script downloads the Go vulnerability database once, and every scan reads
# that copy. On its own, govulncheck fetches it again for each module.
#
# .github/workflows/vulncheck.yml runs the script. scripts/release.sh has a
# scan of its own, of the published modules.

set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

command -v govulncheck >/dev/null || {
  echo "govulncheck is not installed: go install golang.org/x/vuln/cmd/govulncheck@latest" >&2
  exit 1
}

db=$(mktemp -d)
trap 'rm -rf "$db"' EXIT
curl -fsS --retry 5 --retry-all-errors --connect-timeout 10 --max-time 60 \
  -o "$db/vulndb.zip" https://vuln.go.dev/vulndb.zip
unzip -q "$db/vulndb.zip" -d "$db"

modules=("$@")
if [ "${#modules[@]}" -eq 0 ]; then
  mapfile -t modules < <(git ls-files 'go.mod' '*/go.mod' | xargs -n1 dirname | sort)
fi

failed=()
for dir in "${modules[@]}"; do
  echo
  echo "=== $dir"
  code=0
  (cd "$dir" && govulncheck -db "file://$db" -test ./...) || code=$?
  # govulncheck exits with 3 when the code reaches a vulnerability.
  case "$code" in
    0) ;;
    3) failed+=("$dir: its code reaches a known vulnerability") ;;
    *) failed+=("$dir: the scan failed (exit code $code)") ;;
  esac
done

echo
if [ "${#failed[@]}" -eq 0 ]; then
  result="No module reaches a known vulnerability (${#modules[@]} scanned)."
else
  result=$(printf '%s\n\n' "${#failed[@]} of ${#modules[@]} modules failed:"; printf -- '- %s\n' "${failed[@]}")
fi
echo "$result"
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  echo "$result" >> "$GITHUB_STEP_SUMMARY"
fi
[ "${#failed[@]}" -eq 0 ]
