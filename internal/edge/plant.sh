#!/bin/sh
# plant.sh <folder of patches> [flags for go test]: plants each fault in a copy of the program, and says whether the
# net notices. A fault is a patch of product files, as git diff writes it. Nothing in this checkout changes.
#
# Before a part is rewritten: write about forty faults that a user of it would notice, best from real incidents, and add
# a scenario or a kind of world for each that is missed here.
set -eu
folder=$(cd "${1:?name a folder of patches}" && pwd)
shift
cd "$(dirname "$0")/../.."
skip='TestASeedIsAWorld|TestNothingReal'
# What breaks without a fault would count as every fault caught. PLANT_CONTROL=no when another job looks at that.
if [ "${PLANT_CONTROL:-}" != no ]; then
  go test ./internal/edge -timeout 25m -skip "$skip" "$@" > /tmp/control.$$ 2>&1 || {
    echo "the net is not quiet with nothing planted, so nothing can be counted:"
    grep -E 'broken:|another tape|--- FAIL' /tmp/control.$$ | head -5
    rm -f /tmp/control.$$
    exit 1
  }
  rm -f /tmp/control.$$
fi
caught=0 all=0
for fault in "$folder"/*.patch; do
  all=$((all + 1))
  said=$(EDGE_FAULT=$fault go test ./internal/edge -timeout 25m -skip "$skip" "$@" 2>&1) && {
    echo "missed  $(basename "$fault" .patch)"
    continue
  }
  if echo "$said" | grep -qE 'does not apply|build failed|setup failed|exit status 1$'; then
    echo "$said" | grep -qE -- '--- FAIL' || { echo "no fault $(basename "$fault" .patch): $(echo "$said" | tail -3 | tr '\n' ' ')"; continue; }
  fi
  caught=$((caught + 1))
  echo "caught  $(basename "$fault" .patch): $(echo "$said" | sed -nE 's/^ *--- FAIL: (TestScenarios\/|TestWorlds\/)([^ ]*).*/\2/p' | sort -u | tr '\n' ' ')$(echo "$said" | grep -oE 'broken: [a-z-]+' | sort | uniq -c | sort -rn | head -4 | awk '{printf "%s ", $3}')"
done
echo "$caught of $all caught"
