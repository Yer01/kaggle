"""Black-box checks for the synthetic worker's framed pipes and archive."""

import json
import os
from pathlib import Path
import struct
import subprocess
import sys
import tarfile
import unittest
import uuid


ROOT = Path(__file__).resolve().parents[1]
FIXTURE = ROOT / "tests" / "fixtures" / "protocol_worker.py"
MAX_FRAME_BYTES = 32 * 1024 * 1024


def frame(body: bytes) -> bytes:
    return struct.pack(">I", len(body)) + body


def submission(job_id: str, steps: int) -> dict:
    return {"type": "submit", "id": job_id, "total_steps": steps, "payload": {}}


class ProtocolWorkerTest(unittest.TestCase):
    def setUp(self) -> None:
        scratch = ROOT / ".local" / "worker-tests"
        scratch.mkdir(parents=True, exist_ok=True)
        # Inherit the scratch directory's ACL so Windows sandbox processes can share it.
        self.root = scratch / uuid.uuid4().hex
        self.root.mkdir()

    def run_worker(self, data: bytes) -> tuple[int, list[dict], bytes]:
        process = subprocess.run(
            [sys.executable, "-I", "-B", str(FIXTURE)],
            cwd=self.root,
            env={**os.environ, "MULTILORA_ARTIFACT_ROOT": str(self.root)},
            input=data,
            capture_output=True,
            timeout=10,
        )
        events = []
        data = process.stdout
        while data:
            self.assertGreaterEqual(len(data), 4)
            (size,) = struct.unpack(">I", data[:4])
            self.assertGreater(size, 0)
            self.assertLessEqual(size, MAX_FRAME_BYTES)
            self.assertGreaterEqual(len(data) - 4, size)
            events.append(json.loads(data[4 : 4 + size].decode("utf-8")))
            data = data[4 + size :]
        return process.returncode, events, process.stderr

    def test_two_jobs_publish_reproducible_archives(self) -> None:
        ids = ["1" * 32, "2" * 32]
        commands = []
        expected = [{"type": "ready"}]
        for job_id in ids:
            (self.root / job_id).mkdir()
            commands.append(frame(json.dumps(submission(job_id, 2)).encode()))
            expected.append({"type": "started", "id": job_id})
            for step in (1, 2):
                expected.append(
                    {"type": "progress", "id": job_id, "done_steps": step, "loss": 0.0}
                )
            expected.append({"type": "published", "id": job_id})
        code, events, diagnostics = self.run_worker(b"".join(commands))
        self.assertEqual(diagnostics, b"")
        self.assertEqual(code, 0)
        self.assertEqual(events, expected)
        archives = []
        for job_id in ids:
            job_dir = self.root / job_id
            archive = job_dir / "adapter.tar"
            self.assertEqual(list(job_dir.iterdir()), [archive])
            archives.append(archive.read_bytes())
            with tarfile.open(archive, "r:") as tar:
                self.assertEqual(
                    tar.getnames(), ["adapter_config.json", "adapter_model.safetensors"]
                )
                for member in tar.getmembers():
                    self.assertTrue(member.isfile())
                config = tar.extractfile("adapter_config.json")
                weights = tar.extractfile("adapter_model.safetensors")
                if config is None or weights is None:
                    self.fail("fixture tar must contain two readable files")
                self.assertTrue(json.load(config)["synthetic_protocol_fixture"])
                self.assertIn(b"NO MODEL WEIGHTS", weights.read())
        self.assertEqual(archives[0], archives[1])

    def test_eof_and_wire_errors(self) -> None:
        self.assertEqual(self.run_worker(b""), (0, [{"type": "ready"}], b""))
        for data in (
            b"\0",
            struct.pack(">I", MAX_FRAME_BYTES + 1),
            frame(b""),
            struct.pack(">I", 5) + b"abc",
            frame(b"\xff"),
            frame(b"{"),
            frame(b"[]"),
        ):
            with self.subTest(data=data):
                code, events, diagnostics = self.run_worker(data)
                self.assertNotEqual(code, 0)
                self.assertEqual(events, [{"type": "ready"}])
                self.assertIn(b"protocol fixture:", diagnostics)

    def test_invalid_job_and_missing_directory(self) -> None:
        job_id = "a" * 32
        for message in (
            submission("../outside", 1),
            submission(job_id, 0),
            {**submission(job_id, 1), "total_steps": True},
            {**submission(job_id, 1), "payload": None},
            submission(job_id, 1),
        ):
            with self.subTest(message=message):
                wire = frame(json.dumps(message).encode())
                code, events, diagnostics = self.run_worker(wire)
                self.assertNotEqual(code, 0)
                self.assertEqual(events, [{"type": "ready"}])
                self.assertIn(b"protocol fixture:", diagnostics)
        self.assertEqual(list(self.root.iterdir()), [])

    def test_nonfinite_number_is_rejected_before_dispatch(self) -> None:
        job_id = "4" * 32
        job_dir = self.root / job_id
        job_dir.mkdir()
        message = submission(job_id, 1)
        message["payload"] = {"fixture_input": float("nan")}
        code, events, diagnostics = self.run_worker(frame(json.dumps(message).encode()))
        self.assertNotEqual(code, 0)
        self.assertEqual(events, [{"type": "ready"}])
        self.assertIn(b"invalid UTF-8 JSON", diagnostics)
        self.assertEqual(list(job_dir.iterdir()), [])

    def test_existing_archive_is_preserved(self) -> None:
        job_id = "3" * 32
        job_dir = self.root / job_id
        job_dir.mkdir()
        archive = job_dir / "adapter.tar"
        archive.write_bytes(b"prior publication")
        wire = frame(json.dumps(submission(job_id, 1)).encode())
        code, events, diagnostics = self.run_worker(wire)
        self.assertNotEqual(code, 0)
        self.assertIn(b"already has a published archive", diagnostics)
        self.assertNotIn("published", [event["type"] for event in events])
        self.assertEqual(archive.read_bytes(), b"prior publication")


if __name__ == "__main__":
    unittest.main()
