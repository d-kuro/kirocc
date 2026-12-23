---
name: kiro-capture
description: Record the Kiro API calls of kiro-cli (V3 and V2 engines) and of kirocc, and compare the two wire formats. Use when a new kiro-cli version is out, or to check what kiro-cli sends to Kiro and what comes back.
---

# kiro-capture

`scripts/capture.sh` runs a command behind mitmproxy and writes one JSON file per Kiro API call to a new or empty directory. `scripts/compare.sh` compares two of these directories.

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

"$capture" "$out/kirocc" "$kirocc" -port 3457 -response-header-timeout 0 &
curl -sf --retry 20 --retry-connrefused --retry-delay 1 http://localhost:3457/health
env -u CLAUDECODE ANTHROPIC_BASE_URL=http://localhost:3457 ANTHROPIC_AUTH_TOKEN=x \
  claude -p --setting-sources '' --model claude-haiku-5-5 --allowedTools Read -- "$prompt"
pkill -f "$kirocc -port 3457"
wait
```

The V3 engine has two model APIs. If Kiro's rollout flag is on for the account, it calls `/v1/responses`. Otherwise it calls `GenerateAssistantResponse`, the API that kirocc uses. `--gar` turns the flag off in the proxy, so compare kirocc with that run.

The proxy passes a reply on when it is complete. So kirocc must not limit the wait for response headers, and a reply that you interrupt is recorded without its events.

For the V2 engine, use `--v2` instead of `--v3` and `$out/v2` as the directory. For behavior that only the TUI has, run the same command without `--no-interactive` in a terminal pane. The capture ends when kiro-cli exits.

Only calls to `runtime.<region>.kiro.dev` and `management.<region>.kiro.dev` are recorded. `mitmdump.log` names the other hosts, and TLS failures for `telemetry.<region>.kiro.dev` in it are normal. If a new kiro-cli version calls a model on another host, add that host to `HOSTS` in `scripts/addon.py`, check that `SECRET_NAMES` covers its credentials, and capture again. Test changes with `python3 -B scripts/addon_test.py`.

## 2. Compare

From the root of the repository:

```bash
compare=.claude/skills/kiro-capture/scripts/compare.sh
new=_docs/capture/v3.15.0
old=_docs/capture/v3.14.0

"$compare" "$new/v3-gar" "$new/kirocc"
"$compare" "$old/v3-gar" "$new/v3-gar"
"$compare" "$old/v3" "$new/v3" responses
```

The script shows only the names of the fields in the bodies. Read the values with `jq` from the files that it names.

Two captures of the same version can differ. In one of four runs of 3.14.0, V3 left out `reasoning`. Capture again before you report a difference between versions.

A field that kiro-cli sends is often optional. Before you change kirocc, send a request with and without the field and compare the reply, the credits and the cache use.

## 3. Report

Write `_docs/capture/v<version>_comparison_<YYYYMMDD>.md` in the format of the newest report there. Start with the conclusion and what kirocc must change. Then give the differences in a table and the evidence for each one.
