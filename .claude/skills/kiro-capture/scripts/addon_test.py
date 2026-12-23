import json
import struct
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import addon


def frame(event_type: str, payload: dict) -> bytes:
    header = b""
    fields = {":event-type": event_type, ":content-type": "application/json"}
    for name, value in fields.items():
        header += bytes([len(name)]) + name.encode() + b"\x07"
        header += struct.pack(">H", len(value)) + value.encode()
    body = json.dumps(payload).encode()
    prelude = struct.pack(">II", 16 + len(header) + len(body), len(header))
    return prelude + b"\0" * 4 + header + body + b"\0" * 4


def message(headers: dict, content: bytes, **fields) -> SimpleNamespace:
    return SimpleNamespace(
        headers=headers, get_content=lambda strict: content, **fields
    )


def flow(host: str, path: str, response=None, error=None) -> SimpleNamespace:
    request = message(
        {"X-Amz-Target": "KiroRuntimeService.GetProfile", "Authorization": "Bearer x"},
        b'{"accessToken": "aoaX", "q": 1}',
        method="POST",
        host=host,
        path=path,
        pretty_url=f"https://{host}{path}",
    )
    return SimpleNamespace(request=request, response=response, error=error)


class DecodeTest(unittest.TestCase):
    def test_body(self):
        cases = {
            "json": ("application/json", b'{"a": 1}', {"a": 1}),
            "empty": ("application/json", b"", ""),
            "text": ("text/plain", b"hi", "hi"),
            "binary": (
                "application/cbor",
                b"\xbflaccessTokencaoa",
                {"undecoded_bytes": 17},
            ),
            "event stream": (
                "application/vnd.amazon.eventstream",
                frame("initial-response", {"conversationId": "c"})
                + frame("assistantResponseEvent", {"content": "a"}),
                [
                    {"event": "initial-response", "data": {"conversationId": "c"}},
                    {"event": "assistantResponseEvent", "data": {"content": "a"}},
                ],
            ),
            "event stream cut off": (
                "application/vnd.amazon.eventstream",
                frame("assistantResponseEvent", {"content": "a"}) + b"\0\0\0\x40\0\0",
                [
                    {"event": "assistantResponseEvent", "data": {"content": "a"}},
                    {"undecoded_bytes": 6},
                ],
            ),
            "event stream with a wrong length": (
                "application/vnd.amazon.eventstream",
                b"\0" * 20,
                [{"undecoded_bytes": 20}],
            ),
            "sse": (
                "text/event-stream; charset=utf-8",
                b'event: response.created\r\ndata: {"id": 1}\r\n\r\n: ping\r\n\r\ndata: [DONE]\r\n\r\n',
                [
                    {"event": "response.created", "data": {"id": 1}},
                    {"event": None, "data": "[DONE]"},
                ],
            ),
        }
        for name, (content_type, content, want) in cases.items():
            with self.subTest(name):
                self.assertEqual(addon.decode(content, content_type), want)


class RedactTest(unittest.TestCase):
    def test_redact(self):
        cases = {
            "secret key": (
                {"accessToken": "aoaX", "Set-Cookie": "s=1", "a": 1},
                {"accessToken": "[REDACTED]", "Set-Cookie": "[REDACTED]", "a": 1},
            ),
            "nested": (
                [{"credentials": {"token": "s"}}],
                [{"credentials": {"token": "[REDACTED]"}}],
            ),
            "account": (
                {
                    "profileArn": "arn:aws:codewhisperer:us-east-1:123456789012:profile/ABC"
                },
                {"profileArn": "arn:aws:codewhisperer:us-east-1:[REDACTED]"},
            ),
            "account in a url": (
                "https://x/?profileArn=arn%3Aaws%3Acodewhisperer%3Aus-east-1%3A123456789012%3Aprofile%2FABC&a=1",
                "https://x/?profileArn=arn%3Aaws%3Acodewhisperer%3Aus-east-1%3A[REDACTED]&a=1",
            ),
            "usage counts stay": (
                {"inputTokens": 3, "maxOutputTokens": 4},
                {"inputTokens": 3, "maxOutputTokens": 4},
            ),
        }
        for name, (value, want) in cases.items():
            with self.subTest(name):
                self.assertEqual(addon.redact(value), want)


class RecordTest(unittest.TestCase):
    def record(self, *flows) -> dict[str, dict]:
        with tempfile.TemporaryDirectory() as out:
            recorder = addon.Recorder(Path(out))
            for f in flows:
                recorder.response(f)
            return {p.name: json.loads(p.read_text()) for p in Path(out).iterdir()}

    def test_call(self):
        response = message(
            {"Content-Type": "application/json"}, b'{"ok": true}', status_code=200
        )
        host = "management.us-east-1.kiro.dev"
        self.assertEqual(
            self.record(flow(host, "/", response)),
            {
                "001_management_GetProfile_200.json": {
                    "request": {
                        "method": "POST",
                        "url": "https://management.us-east-1.kiro.dev/",
                        "headers": {
                            "x-amz-target": "KiroRuntimeService.GetProfile",
                            "authorization": "[REDACTED]",
                        },
                        "body": {"accessToken": "[REDACTED]", "q": 1},
                    },
                    "response": {
                        "status": 200,
                        "headers": {"content-type": "application/json"},
                        "body": {"ok": True},
                    },
                }
            },
        )

    def test_failed_call(self):
        f = flow("runtime.us-east-1.kiro.dev", "/v1/responses?x=1", error="reset")
        del f.request.headers["X-Amz-Target"]
        [(name, call)] = self.record(f).items()
        self.assertEqual(name, "001_runtime_responses_ERR.json")
        self.assertEqual(call["error"], "reset")

    def test_hosts_with_logins_and_telemetry_are_left_out(self):
        hosts = [
            "oidc.us-east-1.amazonaws.com",
            "prod.us-east-1.auth.desktop.kiro.dev",
            "telemetry.us-east-1.kiro.dev",
            "runtime.us-east-1.kiro.dev.example.com",
        ]
        self.assertEqual(self.record(*(flow(host, "/token") for host in hosts)), {})


if __name__ == "__main__":
    unittest.main()
