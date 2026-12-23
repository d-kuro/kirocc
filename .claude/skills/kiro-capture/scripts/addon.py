"""mitmproxy addon for capture.sh. Writes each HTTP call to a JSON file without credentials."""

import json
import os
import re
import struct
from pathlib import Path

REDACTED = "[REDACTED]"
SECRET_HEADERS = {"authorization", "x-amz-security-token", "cookie", "set-cookie"}
SECRET_KEYS = {
    "accesskeyid",
    "accesstoken",
    "clientid",
    "clientsecret",
    "idtoken",
    "refreshtoken",
    "secretaccesskey",
    "secretkey",
    "sessiontoken",
    "token",
}
SECRET_IN_TEXT = re.compile(
    rf'("(?:{"|".join(SECRET_KEYS)})"\s*:\s*")[^"]*', re.IGNORECASE
)
ACCOUNT_IN_ARN = re.compile(
    r"(arn(:|%3A)aws[\w-]*\2codewhisperer\2[\w-]*\2)\d+\2profile(?:/|%2F)\w+"
)


def redact(value):
    match value:
        case dict():
            return {
                k: REDACTED if k.lower() in SECRET_KEYS and v else redact(v)
                for k, v in value.items()
            }
        case list():
            return [redact(v) for v in value]
        case str():
            value = SECRET_IN_TEXT.sub(rf"\1{REDACTED}", value)
            return ACCOUNT_IN_ARN.sub(rf"\1{REDACTED}", value)
        case _:
            return value


def read_headers(message) -> dict[str, str]:
    headers = {}
    for name, value in message.headers.items(multi=True):
        name = name.lower()
        headers[name] = REDACTED if name in SECRET_HEADERS else value
    return headers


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
    except UnicodeDecodeError:  # CBOR or Protobuf, where redact cannot find credentials
        return {"undecoded_bytes": len(content)}
    if "text/event-stream" in content_type:
        return decode_sse(text)
    return parse_json(text)


def decode_event_stream(content: bytes) -> list[dict]:
    """Every header that Kiro sends is a string (type 7)."""
    events = []
    while content:
        try:
            total, headers_length = struct.unpack_from(">II", content)
            if not 16 <= total <= len(content):
                raise ValueError("incomplete frame")
            headers = {}
            pos, end = 12, 12 + headers_length
            while pos < end:
                name_end = pos + 1 + content[pos]
                kind, length = struct.unpack_from(">BH", content, name_end)
                if kind != 7:
                    raise ValueError(f"header type {kind}")
                value_end = name_end + 3 + length
                name = content[pos + 1 : name_end].decode()
                headers[name] = content[name_end + 3 : value_end].decode()
                pos = value_end
        except (struct.error, ValueError):
            events.append({"undecoded_bytes": len(content)})
            break
        event = headers.get(":event-type") or headers.get(":exception-type")
        payload = content[end : total - 4].decode("utf-8", "replace")
        events.append({"event": event, "data": parse_json(payload)})
        content = content[total:]
    return events


def decode_sse(text: str) -> list[dict]:
    events = []
    for block in re.split(r"\r?\n\r?\n", text):
        fields = [line.partition(":")[::2] for line in block.splitlines()]
        data = [value.removeprefix(" ") for name, value in fields if name == "data"]
        if data:
            event = next(
                (value.strip() for name, value in fields if name == "event"), None
            )
            events.append({"event": event, "data": parse_json("\n".join(data))})
    return events


class Recorder:
    def __init__(self, out: Path):
        self.out = out
        self.count = 0

    def response(self, flow):
        self.count += 1
        request, response = flow.request, flow.response
        operation = request.path.partition("?")[0].rstrip("/").rpartition("/")[2]
        call = {"request": {"method": request.method, "url": request.pretty_url}}
        call["request"] |= self.message(request, operation)
        status = "ERR"
        if response:
            status = response.status_code
            call["response"] = {"status": status} | self.message(response, operation)
        if flow.error:
            call["error"] = str(flow.error)

        target = call["request"]["headers"].get("x-amz-target", "").rpartition(".")[2]
        host = request.host.partition(".")[0]
        name = f"{self.count:03d}_{host}_{target or operation or 'root'}_{status}.json"
        text = json.dumps(redact(call), indent=1, ensure_ascii=False)
        (self.out / name).write_text(text)

    error = response

    @staticmethod
    def message(message, operation: str) -> dict:
        headers = read_headers(message)
        content = message.get_content(strict=False) or b""
        body = decode(content, headers.get("content-type", ""))
        # An OAuth exchange. Any of its fields can be a credential.
        if operation == "token":
            body = dict.fromkeys(body, REDACTED) if isinstance(body, dict) else REDACTED
        return {"headers": headers, "body": body}


class ForceGenerateAssistantResponse:
    """Hides the rollout flag that makes the V3 engine call /v1/responses."""

    def response(self, flow):
        target = flow.request.headers.get("x-amz-target", "")
        if target.endswith(".GetFeatureConfiguration"):
            text = flow.response.text
            flow.response.text = text.replace('"create_response"', '"disabled"')


if "KIRO_CAPTURE_DIR" in os.environ:
    addons = [Recorder(Path(os.environ["KIRO_CAPTURE_DIR"]))]
    if "KIRO_CAPTURE_GAR" in os.environ:
        addons.append(ForceGenerateAssistantResponse())
