import json
import struct
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace

import addon


def frame(event_type: str, payload: dict) -> bytes:
    name, value = b":event-type", event_type.encode()
    header = bytes([len(name)]) + name + b"\x07" + struct.pack(">H", len(value)) + value
    body = json.dumps(payload).encode()
    prelude = struct.pack(">II", 16 + len(header) + len(body), len(header))
    return prelude + b"\0" * 4 + header + body + b"\0" * 4


class Headers(dict):
    def items(self, multi=False):
        return super().items()


def message(headers: dict, content: bytes, **fields) -> SimpleNamespace:
    return SimpleNamespace(
        headers=Headers(headers), get_content=lambda strict: content, **fields
    )


def flow(path="/", headers=None, body=b"{}", response=None) -> SimpleNamespace:
    request = message(
        headers or {},
        body,
        method="POST",
        host="runtime.us-east-1.kiro.dev",
        path=path,
        pretty_url="https://runtime.us-east-1.kiro.dev" + path,
    )
    return SimpleNamespace(request=request, response=response, error=None)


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
                frame("assistantResponseEvent", {"content": "a"})
                + frame("metadataEvent", {"stopReason": "END_TURN"}),
                [
                    {"event": "assistantResponseEvent", "data": {"content": "a"}},
                    {"event": "metadataEvent", "data": {"stopReason": "END_TURN"}},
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
                {"accessToken": "aoaX", "SecretKey": "k", "a": 1},
                {"accessToken": "[REDACTED]", "SecretKey": "[REDACTED]", "a": 1},
            ),
            "nested": (
                [{"credentials": {"SessionToken": "s"}}],
                [{"credentials": {"SessionToken": "[REDACTED]"}}],
            ),
            "json in a string": (
                {"text": 'x {"refreshToken": "aorX"}'},
                {"text": 'x {"refreshToken": "[REDACTED]"}'},
            ),
            "account": (
                {
                    "profileArn": "arn:aws:codewhisperer:us-east-1:123456789012:profile/ABC"
                },
                {"profileArn": "arn:aws:codewhisperer:us-east-1:[REDACTED]"},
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
    def record(self, f) -> tuple[str, dict]:
        with tempfile.TemporaryDirectory() as out:
            addon.Recorder(Path(out)).response(f)
            [path] = Path(out).iterdir()
            return path.name, json.loads(path.read_text())

    def test_call(self):
        response = message(
            {"content-type": "application/json", "set-cookie": "s=1"},
            b'{"ok": true}',
            status_code=200,
        )
        name, call = self.record(
            flow(
                headers={
                    "X-Amz-Target": "KiroRuntimeService.GetFeatureConfiguration",
                    "Authorization": "Bearer aoaX",
                },
                body=b'{"q": 1}',
                response=response,
            )
        )
        self.assertEqual(name, "001_runtime_GetFeatureConfiguration_200.json")
        self.assertEqual(
            call["request"],
            {
                "method": "POST",
                "url": "https://runtime.us-east-1.kiro.dev/",
                "headers": {
                    "x-amz-target": "KiroRuntimeService.GetFeatureConfiguration",
                    "authorization": "[REDACTED]",
                },
                "body": {"q": 1},
            },
        )
        self.assertEqual(
            call["response"],
            {
                "status": 200,
                "headers": {
                    "content-type": "application/json",
                    "set-cookie": "[REDACTED]",
                },
                "body": {"ok": True},
            },
        )

    def test_account_in_the_url(self):
        arn = "arn%3Aaws%3Acodewhisperer%3Aus-east-1%3A"
        _, call = self.record(
            flow(path=f"/?profileArn={arn}123456789012%3Aprofile%2FABC&a=1")
        )
        self.assertEqual(
            call["request"]["url"],
            f"https://runtime.us-east-1.kiro.dev/?profileArn={arn}[REDACTED]&a=1",
        )

    def test_token_exchange_keeps_only_the_field_names(self):
        response = message(
            {"content-type": "application/json"}, b'{"other": "x"}', status_code=200
        )
        name, call = self.record(
            flow(
                path="/v1/token?x=1",
                body=b'{"deviceCode": "d", "grantType": "g"}',
                response=response,
            )
        )
        self.assertEqual(name, "001_runtime_token_200.json")
        self.assertEqual(
            call["request"]["body"],
            {"deviceCode": "[REDACTED]", "grantType": "[REDACTED]"},
        )
        self.assertEqual(call["response"]["body"], {"other": "[REDACTED]"})


if __name__ == "__main__":
    unittest.main()
