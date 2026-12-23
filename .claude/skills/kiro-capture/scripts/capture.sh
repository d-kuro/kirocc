#!/bin/bash
# usage: capture.sh [--gar] DIR COMMAND...
#
# Runs COMMAND and records its Kiro API calls in DIR, one JSON file per call,
# without credentials. --gar keeps the V3 engine on GenerateAssistantResponse.
set -euo pipefail
umask 077

# At the info level, mitmdump can log request headers.
mitmdump=(mitmdump --set flow_detail=0 --set termlog_verbosity=warn --listen-host 127.0.0.1 -s "$(dirname "$0")/addon.py")
if [[ ${1:-} == --gar ]]; then
  # Hides the rollout flag that makes the V3 engine call /v1/responses.
  mitmdump+=(--modify-body '/~hq GetFeatureConfiguration/"create_response"/"disabled"')
  shift
fi
if (($# < 2)); then
  sed -n '2,5s/^# \{0,1\}//p' "$0" >&2
  exit 2
fi
export KIRO_CAPTURE_DIR=$1
shift
if compgen -G "$KIRO_CAPTURE_DIR/*.json" >/dev/null; then
  echo "capture.sh: $KIRO_CAPTURE_DIR already has a capture" >&2
  exit 2
fi
mkdir -p "$KIRO_CAPTURE_DIR"

port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
log=$KIRO_CAPTURE_DIR/mitmdump.log
# Job control gives mitmdump its own process group, so Ctrl-C reaches only COMMAND.
set -m
"${mitmdump[@]}" -p "$port" </dev/null >"$log" 2>&1 &
proxy=$!
set +m
trap 'kill "$proxy" 2>/dev/null || true; wait "$proxy" 2>/dev/null || true' EXIT

until (: <"/dev/tcp/127.0.0.1/$port") 2>/dev/null; do
  if ! kill -0 "$proxy" 2>/dev/null; then
    cat "$log" >&2
    exit 1
  fi
  sleep 0.1
done

# Rust (V2 engine, telemetry) reads SSL_CERT_FILE. Node (V3 engine) reads NODE_EXTRA_CA_CERTS.
ca=$HOME/.mitmproxy/mitmproxy-ca-cert.pem
HTTPS_PROXY=http://127.0.0.1:$port SSL_CERT_FILE=$ca NODE_EXTRA_CA_CERTS=$ca KIRO_NO_AUTO_UPDATE=1 "$@"
