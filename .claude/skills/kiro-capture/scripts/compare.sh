#!/bin/bash
# usage: compare.sh DIR_A DIR_B [OPERATION]
#
# Shows how the last successful OPERATION call differs between two captures: the URL
# and the headers with their values, and the field names of the request and of the
# response events. OPERATION is GenerateAssistantResponse (default) or responses.
set -euo pipefail

if (($# < 2)); then
  sed -n '2,6s/^# \{0,1\}//p' "$0" >&2
  exit 2
fi
# shellcheck disable=SC2012 # addon.py makes the file names
last() { ls "$1"/*_"$2"_200.json | tail -1; }
a=$(last "$1" "${3:-GenerateAssistantResponse}")
b=$(last "$2" "${3:-GenerateAssistantResponse}")

fields='def fields: [paths | map(if type == "number" then "[]" else . end) | join(".")] | unique[];'
compare() {
  echo "== $1"
  local left right
  left=$(jq -rS "$fields $2" "$a")
  right=$(jq -rS "$fields $2" "$b")
  diff <(echo "$left") <(echo "$right") || (($? == 1))
}
echo "< $a"
echo "> $b"
compare 'url and headers' '.request | del(.body)'
# Each client has its own tools, so their schemas always differ.
compare 'request fields' '.request.body | fields | select(contains("inputSchema.") | not)'
compare 'response events' '[.response.body[] | {(.event // "data"): .data}] | fields'
