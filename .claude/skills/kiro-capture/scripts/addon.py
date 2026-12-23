"""mitmproxy addon for capture.sh. Writes each Kiro API call to a JSON file."""

import json
import logging
import os
import re
import struct
from pathlib import Path

logger = logging.getLogger(__name__)

# The other hosts are for logins, telemetry and updates. Their calls are full of credentials.
HOSTS = re.compile(r"(runtime|management)\.[\w-]+\.kiro\.dev")
REDACTED = "[REDACTED]"
SECRET_NAMES = {
    "accesstoken",
    "authorization",
    "cookie",
    "idtoken",
    "refreshtoken",
    "set-cookie",
    "token",
    "x-amz-security-token",
}
ACCOUNT_IN_ARN = re.compile(
    r"(arn(:|%3A)aws[\w-]*\2[\w-]*\2[\w-]*\2)\d{12}(\2profile(/|%2F)\w+)?"
)
EVENT_NAME = re.compile(
    rb":(?:event-type|exception-type|error-code)\x07..([\w-]+)", re.DOTALL
)


def redact(value):
    if isinstance(value, dict):
        return {
            k: REDACTED if k.lower() in SECRET_NAMES and v else redact(v)
            for k, v in value.items()
        }
    if isinstance(value, list):
        return [redact(v) for v in value]
    if isinstance(value, str):
        return ACCOUNT_IN_ARN.sub(rf"\1{REDACTED}", value)
    return value


def parse_json(text: str):
    try:
        return json.loads(text)
    except ValueError:
        return text


def decode(content: bytes, content_type: str):
    if "vnd.amazon.eventstream" in content_type:
        return decode_event_stream(content)
    try:
        text = content.decode()
    except UnicodeDecodeError:  # CBOR or Protobuf, where redact finds nothing
        return {"undecoded_bytes": len(content)}
    if "text/event-stream" in content_type:
        return decode_sse(text)
    return parse_json(text)


def decode_event_stream(content: bytes) -> list[dict]:
    events = []
    while len(content) >= 16:
        total, headers_length = struct.unpack_from(">II", content)
        headers_end = 12 + headers_length
        if not headers_end + 4 <= total <= len(content):
            break
        name = EVENT_NAME.search(content, 12, headers_end)
        payload = content[headers_end : total - 4].decode("utf-8", "replace")
        events.append({"event": name and name[1].decode(), "data": parse_json(payload)})
        content = content[total:]
    if content:
        events.append({"undecoded_bytes": len(content)})
    return events


def decode_sse(text: str) -> list[dict]:
    events = []
    for block in re.split(r"\r?\n\r?\n", text):
        lines = (line.partition(":") for line in block.splitlines())
        fields = {name: value.strip() for name, _, value in lines}
        if "data" in fields:
            events.append(
                {"event": fields.get("event"), "data": parse_json(fields["data"])}
            )
    return events


def read(message) -> dict:
    headers = {name.lower(): value for name, value in message.headers.items()}
    content = message.get_content(strict=False) or b""
    return {
        "headers": headers,
        "body": decode(content, headers.get("content-type", "")),
    }


class Recorder:
    def __init__(self, out: Path):
        self.out = out
        self.count = 0

    def requestheaders(self, flow):
        if HOSTS.fullmatch(flow.request.host):
            self.count += 1
            flow.metadata["number"] = self.count
        else:
            logger.warning("not recorded: %s", flow.request.host)

    def response(self, flow):
        if "number" not in flow.metadata:
            return
        request, response = flow.request, flow.response
        call = {"request": {"method": request.method, "url": request.pretty_url}}
        call["request"] |= read(request)
        if response:
            status = response.status_code
            call["response"] = {"status": status} | read(response)
        if flow.error:
            status = "ERR"
            call["error"] = str(flow.error)

        target = call["request"]["headers"].get("x-amz-target", "").rpartition(".")[2]
        operation = target or Path(request.path.partition("?")[0]).name or "root"
        host = request.host.partition(".")[0]
        name = f"{flow.metadata['number']:03d}_{host}_{operation}_{status}.json"
        text = json.dumps(redact(call), indent=1, ensure_ascii=False)
        (self.out / name).write_text(text)

    error = response


if "KIRO_CAPTURE_DIR" in os.environ:
    addons = [Recorder(Path(os.environ["KIRO_CAPTURE_DIR"]))]
