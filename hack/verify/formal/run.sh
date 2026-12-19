#!/usr/bin/env bash
set -euo pipefail

# Model-check two protocols with TLC: the stop of a managed session
# (stop-protocol/StopProtocol.tla) and the handoff of a session to the machine
# that pulls it (pull-handoff/PullHandoff.tla). Every configuration has an
# expected result, and this script fails when any result differs: the current
# code must pass, and each replayed bug, broken variant and open finding must
# fail on its own property. A model that can no longer fail is caught as surely
# as one that fails. See .agents/skills/verify-stop-protocol/SKILL.md and
# .agents/skills/verify-pull-handoff/SKILL.md.
#
#   hack/verify/formal/run.sh TLA2TOOLS_JAR
jar="${1:?usage: run.sh TLA2TOOLS_JAR}"
here="$(cd "$(dirname "$0")" && pwd)"

command -v java >/dev/null 2>&1 || {
  echo "Missing required tool: java (11 or later)" >&2
  exit 1
}

# model/configuration | expected: pass, or the property TLC must report violated | what it is
checks=(
  "stop-protocol/current|pass|current main, with forced stops and a lost reply: safety, liveness, one outcome"
  "stop-protocol/current-acked|pass|current main, no forced stop: an acknowledged stop is kept"
  "stop-protocol/finding-forced-conclude|AckedStopIsKept|OPEN FINDING: a forced stop concludes before an acknowledged Claude Code or Copilot reply is read"
  "stop-protocol/finding-ended-turn|StopEnds|OPEN FINDING: Claude Code or Copilot whose last turn ended without completing never stops"
  "stop-protocol/pre-fa1fc8ab|StopEnds|fa1fc8ab^: a Codex session whose last turn ended without completing never stopped"
  "stop-protocol/pre-3d1241eb|AckedStopIsKept|3d1241eb^: a stopped quiesce concluded without waiting for its client"
  "stop-protocol/pre-ea67ac41|UnknownStopOnlyWhenUnproven|ea67ac41^: a remote turn_pending answered as unavailable"
  "stop-protocol/pre-1d924314|KilledTurnAcknowledged|1d924314^ (3a0eb0d5): every overtaken stop replied stopping"
  "stop-protocol/pre-3a0eb0d5|OvertakenQuitNotAcknowledged|3a0eb0d5^: an overtaken Codex stop replied stopped"
  "pull-handoff/current|pass|each home has its own operation, with late requests: one owner, one writer, no claim after replacement"
  "pull-handoff/upgrade|pass|one home upgraded during its pull, also: a session handed over is held"
  "pull-handoff/shared-operation|OneOwner|releases up to v0.3.1: every home sent the same operation"
  "pull-handoff/claim-not-final|NoFork|broken: a new pull replaces a claimed one"
  "pull-handoff/claim-after-replacement|ReplacedPullNeverClaims|broken: a replaced pull can still claim"
  "pull-handoff/rm-without-asking|HandedOverIsHeld|broken: rm of an importing session does not ask the executor"
  "pull-handoff/reach-refused|NeverRefused|reached: a replaced pull is refused and rm removes it"
  "pull-handoff/reach-repeated|NeverRepeated|reached: a claim is repeated after its reply was lost"
  "pull-handoff/reach-upgraded|NeverFinishedAfterUpgrade|reached: a pull the old release began finishes after the upgrade"
)

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
java -version 2>&1 | head -1
failed=0
for check in "${checks[@]}"; do
  IFS='|' read -r name expected about <<<"$check"
  model="${name%%/*}"
  specs=("$here/$model"/*.tla)
  out="$work/${name//\//-}.out"
  set +e
  (cd "$here/$model" && java -Xmx1g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 -cleanup \
    -metadir "$work/${name//\//-}" -config "${name##*/}.cfg" "$(basename "${specs[0]}")") >"$out" 2>&1
  status=$?
  set -e
  states="$(grep -Eo '[0-9,]+ distinct states found' "$out" | tail -1 || true)"
  if [[ "$expected" == pass ]]; then
    if [[ $status -eq 0 ]] && grep -q 'Model checking completed. No error has been found.' "$out"; then
      echo "ok   $name: passes ($states) - $about"
      continue
    fi
  # TLC does not name the temporal property it found violated, so a
  # configuration expected to fail one checks only that one.
  elif grep -q "Invariant $expected is violated" "$out" ||
    { grep -q 'Temporal properties were violated' "$out" &&
      [[ "$(grep -E '^PROPERT(Y|IES) ' "$here/$name.cfg")" =~ ^PROPERT(Y|IES)\ $expected$ ]]; }; then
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
  echo "A model no longer gives its recorded results; see .agents/skills/verify-MODEL/SKILL.md" >&2
  exit 1
fi
