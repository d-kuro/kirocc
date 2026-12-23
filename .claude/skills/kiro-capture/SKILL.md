---
name: kiro-capture
description: Record the HTTPS calls of kiro-cli (V3 and V2 engines) and of kirocc, and compare the two wire formats. Use when a new kiro-cli version is out, or to check what kiro-cli sends to Kiro and what comes back.
---

# kiro-capture

`scripts/capture.sh` runs a command behind mitmproxy and writes one JSON file per HTTPS call to a new or empty directory.

The files have no credentials and no account ID. They still have prompts, local paths and model IDs that only your organization sees. Keep them in `_docs/`, which git ignores. Do not copy their values into code, tests, commits or PRs.

## 1. Capture

Prerequisites: `brew install mitmproxy`, and `kiro-cli whoami` shows a login.

Send the same prompt from each client. Use one that needs a tool call, because the second request then has history and a tool result.

```bash
capture=$PWD/.claude/skills/kiro-capture/scripts/capture.sh
out=$PWD/_docs/capture/v$(kiro-cli --version | awk '{print $2}')
make build && kirocc=$PWD/dist/kirocc
cd "$(mktemp -d)" && echo 'The magic number is 4217.' > note.txt
prompt='Read note.txt with your file reading tool. Reply with the magic number.'
chat=(kiro-cli chat --no-interactive --trust-tools=fs_read --model claude-haiku-5.5)

"$capture" "$out/v3" "${chat[@]}" --v3 "$prompt"
"$capture" --gar "$out/v3-gar" "${chat[@]}" --v3 "$prompt"
"$capture" "$out/v2" "${chat[@]}" --v2 "$prompt"

"$capture" "$out/kirocc" "$kirocc" -port 3457 &
sleep 5
env -u CLAUDECODE ANTHROPIC_BASE_URL=http://localhost:3457 ANTHROPIC_AUTH_TOKEN=x \
  claude -p --setting-sources '' --model claude-haiku-5-5 --allowedTools Read -- "$prompt"
pkill -f "$kirocc -port 3457"
```

The V3 engine has two model APIs. If Kiro's rollout flag is on for the account, it calls `/v1/responses`. Otherwise it calls `GenerateAssistantResponse`, the API that kirocc uses. `--gar` turns the flag off in the proxy, so compare kirocc with that run.

For behavior that only the TUI has, run the same command without `--no-interactive` in a terminal pane. The capture ends when kiro-cli exits.

`mitmdump.log` lists the TLS failures. A failure for `telemetry.<region>.kiro.dev` is normal.

## 2. Compare

File names are `NNN_<host>_<operation>_<status>.json`. In a streamed response, `.response.body` is a list of `{event, data}`.

`$out` is the directory from step 1.

```bash
shape() { jq -r '.request | [paths(scalars | true) | map(if type == "number" then "[]" else . end) | join(".")] | unique[]' "$1" | grep -v inputSchema; }
events() { jq -r '.response.body[] | .event // .data.type? // .data' "$1" | sort | uniq -c; }
last() { ls "$out/$1"/*_"${2:-GenerateAssistantResponse}"_200.json | tail -1; }

diff <(shape "$(last v3-gar)") <(shape "$(last kirocc)")
diff <(jq -S .request.headers "$(last v3-gar)") <(jq -S .request.headers "$(last kirocc)")
events "$(last v3-gar)"
events "$(last v3 responses)"
```

`shape` leaves out the tool schemas, because each client has its own tools.

Compare with the captures of the previous kiro-cli version in the same way.

A field that kiro-cli sends is often optional. Before you change kirocc, send a request with and without the field and compare the reply, the credits and the cache use.

## 3. Report

Write `_docs/capture/v<version>_comparison_<YYYYMMDD>.md` in the format of the newest report there. Start with the conclusion and what kirocc must change. Then give the differences in a table and the evidence for each one.

If a new response field looks like a credential, add its name to `SECRET_KEYS` in `scripts/addon.py`, and capture again. Run the tests with `cd scripts && python3 -B -m unittest addon_test`.
