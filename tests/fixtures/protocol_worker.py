"""Test-only subprocess for exercising the Go worker protocol without a model."""

import io
import json
import os
from pathlib import Path
import re
import struct
import sys
import tarfile
from typing import BinaryIO, NoReturn


MAX_FRAME_BYTES = 32 * 1024 * 1024
HEADER = struct.Struct(">I")
JOB_ID = re.compile(r"[0-9a-f]{32}")


class ProtocolError(ValueError):
    """The peer sent a frame that the fixture cannot process."""


def reject_nonfinite(_: str) -> NoReturn:
    raise ProtocolError("nonfinite JSON number")


def receive(stream: BinaryIO) -> dict | None:
    header = stream.read(HEADER.size)
    if not header:
        return None
    if len(header) != HEADER.size:
        raise ProtocolError("truncated frame header")
    (length,) = HEADER.unpack(header)
    if not 0 < length <= MAX_FRAME_BYTES:
        raise ProtocolError("frame length outside allowed range")
    data = stream.read(length)
    if len(data) != length:
        raise ProtocolError("truncated frame body")
    try:
        message = json.loads(data.decode("utf-8"), parse_constant=reject_nonfinite)
    except (ValueError, RecursionError):
        raise ProtocolError("invalid UTF-8 JSON") from None
    if not isinstance(message, dict):
        raise ProtocolError("expected an object")
    return message


def send(stream: BinaryIO, event: dict) -> None:
    data = json.dumps(event, separators=(",", ":"), allow_nan=False).encode("utf-8")
    stream.write(HEADER.pack(len(data)) + data)
    stream.flush()


def publish(job_dir: Path) -> None:
    archive_path = job_dir / "adapter.tar"
    if archive_path.exists() or archive_path.is_symlink():
        raise ProtocolError("job already has a published archive")
    # Exclusive creation also rejects a stale partial file from an earlier run.
    partial = job_dir / "adapter.tar.partial"
    members = {
        "adapter_config.json": b'{"synthetic_protocol_fixture":true}\n',
        "adapter_model.safetensors": b"SYNTHETIC PROTOCOL FIXTURE: NO MODEL WEIGHTS\n",
    }
    with partial.open("xb") as file:
        with tarfile.open(fileobj=file, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            for name, content in members.items():
                member = tarfile.TarInfo(name)
                member.size = len(content)
                tar.addfile(member, io.BytesIO(content))
    partial.replace(archive_path)


def run(artifact_root: Path, source: BinaryIO, sink: BinaryIO) -> None:
    if not artifact_root.is_absolute() or not artifact_root.is_dir():
        raise ProtocolError("MULTILORA_ARTIFACT_ROOT must name an existing absolute directory")
    root = artifact_root.resolve()
    send(sink, {"type": "ready"})
    while (message := receive(source)) is not None:
        job_id = message.get("id")
        steps = message.get("total_steps")
        if message.get("type") != "submit" or not isinstance(message.get("payload"), dict):
            raise ProtocolError("expected a submit message with a payload object")
        if not isinstance(job_id, str) or not JOB_ID.fullmatch(job_id):
            raise ProtocolError("expected a server-generated job ID")
        if type(steps) is not int or steps < 1:
            raise ProtocolError("expected a positive integer for total_steps")
        job_dir = root / job_id
        if job_dir.resolve() != job_dir or not job_dir.is_dir():
            raise ProtocolError("expected a server-created job directory")
        send(sink, {"type": "started", "id": job_id})
        for step in range(1, steps + 1):
            send(sink, {"type": "progress", "id": job_id, "done_steps": step, "loss": 0.0})
        publish(job_dir)
        send(sink, {"type": "published", "id": job_id})


if __name__ == "__main__":
    try:
        root_path = os.environ.get("MULTILORA_ARTIFACT_ROOT", "")
        run(Path(root_path), sys.stdin.buffer, sys.stdout.buffer)
    except ProtocolError as error:
        sys.exit(f"protocol fixture: {error}")
    except OSError:
        sys.exit("protocol fixture: worker I/O failed")
