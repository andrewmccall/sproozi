#!/usr/bin/env bash
set -euo pipefail

# Model-check the managed-session stop protocol (stop-protocol/StopProtocol.tla)
# with TLC. Every configuration has an expected result, and this script fails
# when any result differs: current main must pass, and each replayed bug and
# each open finding must fail on its own property. A model that can no longer
# fail is caught as surely as one that fails. See
# .agents/skills/verify-stop-protocol/SKILL.md.
#
#   hack/verify/formal/run.sh TLA2TOOLS_JAR
jar="${1:?usage: run.sh TLA2TOOLS_JAR}"
here="$(cd "$(dirname "$0")" && pwd)"
model="$here/stop-protocol"

command -v java >/dev/null 2>&1 || {
  echo "Missing required tool: java (11 or later)" >&2
  exit 1
}

# configuration | expected: pass, or the property TLC must report violated | what it is
checks=(
  "current|pass|current main, with forced stops and a lost reply: safety, liveness, one outcome"
  "current-acked|pass|current main, no forced stop: an acknowledged stop is kept"
  "finding-forced-conclude|AckedStopIsKept|OPEN FINDING: a forced stop concludes before an acknowledged Claude Code or Copilot reply is read"
  "pre-3d1241eb|AckedStopIsKept|3d1241eb^: a stopped quiesce concluded without waiting for its client"
  "pre-ea67ac41|UnknownStopOnlyWhenUnproven|ea67ac41^: a remote turn_pending answered as unavailable"
  "pre-1d924314|KilledTurnAcknowledged|1d924314^ (3a0eb0d5): every overtaken stop replied stopping"
  "pre-3a0eb0d5|OvertakenQuitNotAcknowledged|3a0eb0d5^: an overtaken Codex stop replied stopped"
)

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
java -version 2>&1 | head -1
failed=0
for check in "${checks[@]}"; do
  IFS='|' read -r name expected about <<<"$check"
  out="$work/$name.out"
  set +e
  (cd "$model" && java -Xmx1g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 -cleanup \
    -metadir "$work/$name" -config "$name.cfg" StopProtocol.tla) >"$out" 2>&1
  status=$?
  set -e
  states="$(grep -Eo '[0-9,]+ distinct states found' "$out" | tail -1 || true)"
  if [[ "$expected" == pass ]]; then
    if [[ $status -eq 0 ]] && grep -q 'Model checking completed. No error has been found.' "$out"; then
      echo "ok   $name: passes ($states) - $about"
      continue
    fi
  elif grep -q "Invariant $expected is violated" "$out"; then
    steps="$(grep -Eo '^State [0-9]+: <[A-Za-z]+' "$out" | sed 's/.*<//' | tr '\n' ' ')"
    echo "ok   $name: fails $expected as expected - $about"
    echo "     trace: $steps"
    continue
  fi
  failed=1
  echo "FAIL $name: expected ${expected}, TLC exited $status - $about" >&2
  cat "$out" >&2
done
if [[ $failed -ne 0 ]]; then
  echo "The stop-protocol model no longer gives its recorded results; see .agents/skills/verify-stop-protocol/SKILL.md" >&2
  exit 1
fi
