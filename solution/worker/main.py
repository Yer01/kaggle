"""Training worker: one process per GPU, base model resident, one job at a time.

The Go service starts one copy per GPU (CUDA_VISIBLE_DEVICES is set per child) and talks to it over
length-prefixed JSON frames on stdin/stdout. Diagnostics go to stderr and never contain tokens or
example text.

Each job trains a fresh PEFT LoRA adapter on the frozen fp16 base, following brief §1.3-1.4:
Soup formatting and assistant-only labels, ceil(n / batch_size) * epochs AdamW steps, step loss =
mean over the step's answer tokens, per-adapter gradient clipping at 1.0, constant lr, fp32 LoRA
weights under fp16 autocast. All randomness of a job comes from its own seed.
"""

import io
import json
import math
import os
import queue
import re
import struct
import sys
import tarfile
import tempfile
import threading
import time
import traceback
from pathlib import Path

HEADER = struct.Struct(">I")
MAX_FRAME_BYTES = 32 * 1024 * 1024
JOB_ID = re.compile(r"[0-9a-f]{32}")
# Padded tokens per micro-batch. The baseline uses the same cap (soup_ref.REF_MICRO_TOKENS) to fit a T4.
MICRO_TOKENS = 2048
CLIP_NORM = 1.0
ADAMW_BETAS = (0.9, 0.999)
ADAMW_EPS = 1e-8
WEIGHT_DECAY = 0.01
IGNORE = -100
ADAPTER_FILES = ("adapter_config.json", "adapter_model.safetensors")
DEFAULT_MODEL = "Qwen/Qwen3-0.6B"


class ProtocolError(ValueError):
    """The service sent a frame the worker cannot process."""


def log(message: str) -> None:
    print(f"worker[{os.environ.get('CUDA_VISIBLE_DEVICES', '?')}] {time.strftime('%H:%M:%S')} {message}",
          file=sys.stderr, flush=True)


def receive(stream) -> dict | None:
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
    message = json.loads(data.decode("utf-8"))
    if not isinstance(message, dict):
        raise ProtocolError("expected an object")
    return message


class Sender:
    def __init__(self, stream):
        self.stream = stream
        self.lock = threading.Lock()

    def send(self, event: dict) -> None:
        data = json.dumps(event, separators=(",", ":"), allow_nan=False).encode("utf-8")
        with self.lock:
            self.stream.write(HEADER.pack(len(data)) + data)
            self.stream.flush()


class Trainer:
    def __init__(self, model_path: str):
        import torch
        from transformers import AutoModelForCausalLM, AutoTokenizer
        from soup_cli.data.formats import format_to_messages
        from soup_cli.data.loss_mask import build_assistant_only_labels

        self.torch = torch
        self.cuda = torch.cuda.is_available()
        self.device = torch.device("cuda:0" if self.cuda else "cpu")
        self.tok = AutoTokenizer.from_pretrained(model_path)
        self.pad_id = self.tok.pad_token_id if self.tok.pad_token_id is not None else 0
        dtype = torch.float16 if self.cuda else torch.float32
        self.base = AutoModelForCausalLM.from_pretrained(model_path, dtype=dtype).to(self.device)
        self.base.config.use_cache = False
        for p in self.base.parameters():
            p.requires_grad_(False)
        self.format_to_messages = format_to_messages
        self.build_labels = build_assistant_only_labels

    def encode(self, row: dict, max_len: int):
        messages = self.format_to_messages(row, "alpaca")["messages"]
        out = self.build_labels(messages, self.tok, max_length=max_len)
        return list(out["input_ids"]), list(out["labels"])

    def train(self, payload: dict, total_steps: int, job_dir: Path, report) -> None:
        torch = self.torch
        from peft import LoraConfig, get_peft_model

        lora, train = payload["lora"], payload["train"]
        rows = payload["examples"]
        bs, epochs, max_len = int(train["batch_size"]), int(train["epochs"]), int(train["max_len"])
        seed, lr = int(train["seed"]), float(train["lr"])
        steps_per_epoch = math.ceil(len(rows) / bs)
        if steps_per_epoch * epochs != total_steps:
            raise ValueError("step count disagrees with the service")
        encoded = [self.encode(row, max_len) for row in rows]

        # PEFT draws the Kaiming-uniform init of lora_A from the global CPU generator.
        torch.manual_seed(seed)
        config = LoraConfig(r=int(lora["r"]), lora_alpha=float(lora["alpha"]), target_modules=list(lora["targets"]),
                            lora_dropout=0.0, bias="none", task_type="CAUSAL_LM")
        model = get_peft_model(self.base, config)  # adapter weights are upcast to fp32 by default
        try:
            model.train()
            params = [p for p in model.parameters() if p.requires_grad]
            opt = torch.optim.AdamW(params, lr=lr, betas=ADAMW_BETAS, eps=ADAMW_EPS, weight_decay=WEIGHT_DECAY)
            scaler = torch.amp.GradScaler("cuda", enabled=self.cuda)
            order_gen = torch.Generator().manual_seed(seed)
            causal_lm = model.base_model.model
            done, last_loss = 0, 0.0
            for _ in range(epochs):
                order = torch.randperm(len(encoded), generator=order_gen).tolist()
                for start in range(0, len(order), bs):
                    batch = [encoded[i] for i in order[start:start + bs]]
                    loss = self.step(causal_lm, batch, params, opt, scaler)
                    done += 1
                    if math.isfinite(loss):
                        last_loss = loss
                    report(done, last_loss)
            self.publish(model, job_dir)
        finally:
            self.base = model.unload()
            if hasattr(self.base, "peft_config"):
                del self.base.peft_config
            del model
            if self.cuda:
                torch.cuda.empty_cache()

    def step(self, causal_lm, batch, params, opt, scaler) -> float:
        torch = self.torch
        import torch.nn.functional as F

        n_targets = sum(sum(1 for x in labels[1:] if x != IGNORE) for _, labels in batch)
        if n_targets == 0:
            # Fully truncated answers: nothing to learn, and AdamW must not apply weight decay alone.
            return float("nan")
        total = 0.0
        for group in micro_batches(batch):
            width = max(len(ids) for ids, _ in group)
            ids = torch.full((len(group), width), self.pad_id, dtype=torch.long)
            att = torch.zeros((len(group), width), dtype=torch.long)
            lab = torch.full((len(group), width), IGNORE, dtype=torch.long)
            for r, (i, l) in enumerate(group):
                ids[r, :len(i)] = torch.tensor(i)
                att[r, :len(i)] = 1
                lab[r, :len(l)] = torch.tensor(l)
            ids, att, lab = ids.to(self.device), att.to(self.device), lab.to(self.device)
            with torch.autocast("cuda", dtype=torch.float16, enabled=self.cuda):
                hidden = causal_lm.model(input_ids=ids, attention_mask=att).last_hidden_state
                targets = lab[:, 1:]
                mask = targets != IGNORE
                # Project only answer positions through the 152k-word head: same loss, far less memory.
                logits = causal_lm.lm_head(hidden[:, :-1][mask])
            loss_sum = F.cross_entropy(logits.float(), targets[mask], reduction="sum")
            scaler.scale(loss_sum / n_targets).backward()
            total += loss_sum.item()
        scaler.unscale_(opt)
        torch.nn.utils.clip_grad_norm_(params, CLIP_NORM)
        scaler.step(opt)
        scaler.update()
        opt.zero_grad(set_to_none=True)
        return total / n_targets

    @staticmethod
    def publish(model, job_dir: Path) -> None:
        archive = job_dir / "adapter.tar"
        partial = job_dir / "adapter.tar.partial"
        with tempfile.TemporaryDirectory(dir=job_dir) as tmp:
            model.save_pretrained(tmp)
            with partial.open("xb") as file:
                with tarfile.open(fileobj=file, mode="w", format=tarfile.USTAR_FORMAT) as tar:
                    for name in ADAPTER_FILES:
                        data = (Path(tmp) / name).read_bytes()
                        member = tarfile.TarInfo(name)
                        member.size = len(data)
                        member.mtime = int(time.time())
                        member.mode = 0o644
                        tar.addfile(member, io.BytesIO(data))
        partial.replace(archive)


def micro_batches(batch):
    """Split a logical step so each micro-batch pads to at most MICRO_TOKENS tokens (one row minimum)."""
    groups, current = [], []
    for item in sorted(batch, key=lambda e: len(e[0])):
        width = max([len(item[0])] + [len(e[0]) for e in current])
        if current and width * (len(current) + 1) > MICRO_TOKENS:
            groups.append(current)
            current = []
        current.append(item)
    if current:
        groups.append(current)
    return groups


def reader(source, jobs: queue.PriorityQueue) -> None:
    """Drains stdin while training runs so the service never blocks on a full pipe."""
    seq = 0
    try:
        while (message := receive(source)) is not None:
            if message.get("type") != "submit":
                raise ProtocolError("expected a submit message")
            payload = message.get("payload")
            tier = payload.get("tier") if isinstance(payload, dict) else None
            seq += 1
            # Fast jobs first, then arrival order, like the baseline queue.
            jobs.put((0 if tier == "fast" else 1, seq, message))
    except Exception as error:  # A broken input stream ends the worker; the service fails its jobs.
        log(f"input stream failed: {type(error).__name__}")
    jobs.put((2, sys.maxsize, None))


def warm_up(trainer: Trainer, root: Path) -> None:
    """Runs one tiny job end to end before readiness so kernels and the export path are proven."""
    payload = {"tier": "batch", "lora": {"r": 4, "alpha": 8, "targets": ["q_proj", "v_proj"]},
               "train": {"lr": 1e-4, "epochs": 1, "batch_size": 2, "max_len": 64, "seed": 0},
               "examples": [{"instruction": "Say hello.", "output": "Hello."},
                            {"instruction": "Count to three.", "output": "One, two, three."}]}
    with tempfile.TemporaryDirectory(dir=root) as tmp:
        trainer.train(payload, 1, Path(tmp), lambda done, loss: None)


def main() -> int:
    root = Path(os.environ.get("MULTILORA_ARTIFACT_ROOT", ""))
    if not root.is_absolute() or not root.is_dir():
        log("MULTILORA_ARTIFACT_ROOT must name an existing absolute directory")
        return 2
    root = root.resolve()
    model_path = os.environ.get("MULTILORA_MODEL", DEFAULT_MODEL)
    # Keep a private handle for protocol frames, then point fd 1 at stderr so library prints
    # (Python or native) can never corrupt the event stream.
    protocol_out = os.fdopen(os.dup(sys.stdout.fileno()), "wb")
    os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
    sys.stdout = sys.stderr
    sender = Sender(protocol_out)
    t0 = time.time()
    trainer = Trainer(model_path)
    warm_up(trainer, root)
    log(f"ready in {time.time() - t0:.1f}s on {trainer.device}")
    sender.send({"type": "ready"})

    jobs: queue.PriorityQueue = queue.PriorityQueue()
    threading.Thread(target=reader, args=(sys.stdin.buffer, jobs), daemon=True).start()
    while True:
        _, _, message = jobs.get()
        if message is None:
            return 0
        job_id, steps = message.get("id"), message.get("total_steps")
        if not isinstance(job_id, str) or not JOB_ID.fullmatch(job_id) or type(steps) is not int or steps < 1:
            log("rejected a malformed submit frame")
            return 2
        job_dir = root / job_id
        sender.send({"type": "started", "id": job_id})
        t_job = time.time()
        try:
            if job_dir.resolve() != job_dir or not job_dir.is_dir():
                raise ProtocolError("expected a server-created job directory")
            trainer.train(message["payload"], steps, job_dir,
                          lambda done, loss: sender.send({"type": "progress", "id": job_id, "done_steps": done,
                                                          "loss": loss}))
        except Exception:
            # Tracebacks name code locations only; payload text is never formatted into messages here.
            log(f"job {job_id[:8]} failed:\n{traceback.format_exc(limit=8)}")
            sender.send({"type": "failed", "id": job_id})
            continue
        log(f"job {job_id[:8]} done: {steps} steps in {time.time() - t_job:.1f}s")
        sender.send({"type": "published", "id": job_id})


if __name__ == "__main__":
    sys.exit(main())
