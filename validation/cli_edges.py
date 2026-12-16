#!/usr/bin/env python3
"""Transfer helper regression tests. Run with python3 validation/cli_edges.py."""
import hashlib
import importlib.util
import io
import os
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch


tool = Path(__file__).resolve().parents[1] / "tools/filebrowser-transfer.py"
spec = importlib.util.spec_from_file_location("fbtransfer", tool)
cli = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cli)


def reply(body=b"", **headers):
    response = io.BytesIO(body)
    response.status = 200
    response.headers = headers
    return response


class TransferCheckpoints(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        env = patch.dict(os.environ, {"FB_API_TOKEN": "fbk_fixture"})
        env.start()
        self.addCleanup(env.stop)
        self.args = SimpleNamespace(server="http://localhost/fb", token_file=None,
                                    state=str(root / "state.json"), overwrite=False,
                                    timeout=10, chunk_size=1024)
        self.client = cli.Client(self.args)
        self.target = root / "target.bin"
        self.partial = root / "target.bin.fb-part"
        self.path = "/api/raw/file"
        self.source = root / "source.bin"
        self.source.write_bytes(b"abc")
        self.upload_id = "1" * 32
        self.location = "/fb/api/uploads/" + self.upload_id

    def stale_partial(self):
        self.partial.write_bytes(b"old")
        self.client.item("download", self.path, str(self.target)).update(validator='"old"')
        self.client.save()

    def test_empty_replacement_never_publishes_stale_bytes(self):
        self.stale_partial()
        self.client.request = Mock(return_value=reply(ETag='"new"', **{"Content-Length": "0"}))
        self.client.download(self.target, self.path)
        self.assertEqual(self.target.read_bytes(), b"")
        self.assertFalse(self.partial.exists())

    def test_crash_after_saving_new_validator_before_get(self):
        self.stale_partial()
        head = {"ETag": '"new"', "Content-Length": "5"}
        self.client.request = Mock(side_effect=[reply(**head), KeyboardInterrupt()])
        with self.assertRaises(KeyboardInterrupt):
            self.client.download(self.target, self.path)
        self.assertFalse(self.target.exists())
        resumed = cli.Client(self.args)
        resumed.request = Mock(side_effect=[reply(**head), reply(b"fresh", **head)])
        resumed.download(self.target, self.path)
        self.assertEqual(resumed.request.call_args.kwargs["headers"], {})
        self.assertEqual(self.target.read_bytes(), b"fresh")

    def test_bad_hash_is_not_reused_as_a_complete_partial(self):
        head = {"ETag": '"same"', "Content-Length": "3"}
        wanted = hashlib.sha256(b"abc").hexdigest()
        self.client.request = Mock(side_effect=[reply(**head), reply(b"bad", **head)])
        with self.assertRaisesRegex(cli.TransferError, "SHA-256"):
            self.client.download(self.target, self.path, wanted)
        self.assertEqual(self.partial.read_bytes(), b"bad")
        resumed = cli.Client(self.args)
        resumed.request = Mock(side_effect=[reply(**head), reply(b"abc", **head)])
        resumed.download(self.target, self.path, wanted)
        self.assertEqual(self.target.read_bytes(), b"abc")

    def info(self, **fields):
        return {"id": self.upload_id, "status": "uploading", "length": 3,
                "offset": 0, "path": "/file", **fields}

    def test_creation_failure_cannot_adopt_another_session(self):
        other = self.info(status="ready", offset=3, sha256=hashlib.sha256(b"xyz").hexdigest(),
                          modified=str(self.source.stat().st_mtime_ns // 1000000))
        self.client.json = Mock(side_effect=[[{"exists": False}], [other], other])
        self.client.request = Mock(side_effect=cli.TransferError("HTTP 409"))
        with self.assertRaisesRegex(cli.TransferError, "HTTP 409"):
            self.client.upload(self.source, "/file")
        self.client.json.assert_called_once_with("POST", "/api/conflicts/", {"paths": ["/file"]})
        row = self.client.item("upload", str(self.source), "/file")
        self.assertNotIn("id", row)
        key = self.client.request.call_args.kwargs["headers"]["Idempotency-Key"]
        resumed = cli.Client(self.args)
        resumed.request = Mock(side_effect=cli.TransferError("still unavailable"))
        with self.assertRaisesRegex(cli.TransferError, "still unavailable"):
            resumed.upload(self.source, "/file")
        self.assertEqual(key, resumed.request.call_args.kwargs["headers"]["Idempotency-Key"])
        self.source.write_bytes(b"different")
        with self.assertRaisesRegex(cli.TransferError, "Local file changed"):
            resumed.upload(self.source, "/file")
        resumed.request.assert_called_once()

    def test_truncated_source_stops_before_empty_patch(self):
        def metadata(method, path, *args):
            if method == "POST":
                return [{"exists": False}]
            self.source.write_bytes(b"")
            return self.info()
        self.client.json = metadata
        self.client.request = Mock(return_value=reply(Location=self.location))
        with self.assertRaisesRegex(cli.TransferError, "truncated"):
            self.client.upload(self.source, "/file")
        self.client.request.assert_called_once()

    def test_patch_must_advance_within_the_sent_chunk(self):
        for offset in ("0", "-1", "4"):
            with self.subTest(offset=offset):
                client = cli.Client(self.args)
                client.json = Mock(side_effect=[[{"exists": False}], self.info()])
                client.request = Mock(side_effect=[
                    reply(Location=self.location), reply(**{"Upload-Offset": offset})
                ])
                with self.assertRaisesRegex(cli.TransferError, "offset"):
                    client.upload(self.source, "/file", row={})

    def test_rejection_after_lost_patch_response_is_terminal(self):
        self.client.json = Mock(side_effect=[
            [{"exists": False}], self.info(), self.info(status="rejected", offset=3)
        ])
        self.client.request = Mock(side_effect=[reply(Location=self.location),
                                                cli.TransferError("lost response")])
        with self.assertRaisesRegex(cli.TransferError, "rejected"):
            self.client.upload(self.source, "/file")

    def test_publication_requires_matching_hash(self):
        self.client.json = Mock(side_effect=[
            [{"exists": False}], self.info(),
            self.info(status="ready", offset=3, sha256=hashlib.sha256(b"xyz").hexdigest())
        ])
        self.client.request = Mock(side_effect=[
            reply(Location=self.location), reply(**{"Upload-Offset": "3"})
        ])
        with self.assertRaisesRegex(cli.TransferError, "SHA-256"):
            self.client.upload(self.source, "/file")
        self.assertNotEqual(self.client.item("upload", str(self.source), "/file").get("status"), "ready")


if __name__ == "__main__":
    unittest.main()
