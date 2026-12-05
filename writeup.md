# Multi-LoRA backend: resident base, lean per-job training

The attached notebook builds the solution in `/kaggle/working/solution` and runs the official harness on the open seed. Its results are in the notebook output (`stand-out/score.md`).

## How the service works

- **Go HTTP service** (`solution/cmd/server/`, standard library only):
  - Serves the four endpoints on `127.0.0.1:8000`.
  - Validates jobs (400 on invalid input).
  - Issues a fresh job ID and a secret bearer token from `crypto/rand`. Only a SHA-256 of the token is stored.
  - Answers status and adapter requests with an unknown ID, a missing token, a wrong token or another job's token with the same 404.
  - Returns 409 until the adapter archive is published.
  - Assigns each job to the GPU worker with the least remaining steps.
  - Supervises both workers. `/v1/stats` returns 200 only after both have loaded the model and finished a warm-up job.
- **One Python worker per T4** (`solution/worker/main.py`):
  - Loads Qwen3-0.6B once in fp16 and keeps it resident. The base weights are frozen.
  - Receives jobs from Go as length-prefixed JSON frames on stdin, read on a background thread so the service never blocks on a busy worker.
  - Runs fast jobs before batch jobs.
  - For each job, attaches a fresh PEFT LoRA adapter, trains it, exports it, and detaches it again (`unload()`), so the next job starts from the clean base.
- **Publication:** the adapter is saved with `save_pretrained`. Exactly `adapter_config.json` and `adapter_model.safetensors` are written into a tar next to the job, which is then renamed into place atomically. Only after the rename does Go report `done`.
- **Startup:** `run.sh` installs `soup-cli[train]==0.78.0`, removes `torchao`, downloads the model, switches Hugging Face to offline mode, and starts the service. Nothing uses the network after readiness, and the service never reads the harness files.

## Training (brief §1.3–1.4)

- **Formatting and labels:** soup-cli's own `format_to_messages(row, "alpaca")` and `build_assistant_only_labels(..., max_length=max_len)`, the same functions the harness uses to evaluate.
- **Steps:** `ceil(n / batch_size) × epochs`. The last step of each epoch takes the remainder, and there is no early stopping.
- **Example order:** a fresh permutation each epoch, from a generator seeded by the job's own seed.
- **Step loss:** the mean over all answer tokens in the step. A step is split into micro-batches of at most 2048 padded tokens, the same cap the baseline uses. Each micro-batch's summed token loss is divided by the token count of the whole step before backward, so the accumulated gradient equals the gradient of the step loss.
- **Logits at answer positions only:** the 152k-word output layer is applied only where a label exists. The loss is identical, with far less memory and compute.
- **Optimizer:** AdamW with betas (0.9, 0.999), eps 1e-8, weight decay 0.01, constant lr and no warmup. Gradients are clipped to norm 1.0 per adapter.
- **Precision:** fp16 autocast over the fp16 base, LoRA weights and optimizer state in fp32, and a GradScaler, the same precision setup as the baseline's Trainer.
- **LoRA:** PEFT default initialisation (A Kaiming-uniform from the job's seed, B zero), dropout 0, `alpha / r` scaling.
- **Isolation:** one job trains at a time on each GPU, with its own adapter, optimizer, RNG and data, so no other user's examples or gradients can reach it. Nothing is cached or reused between jobs.

## What I did not get to

The brief's main idea is a shared forward/backward pass that trains several users' adapters together. The plan for it is in the repository (`SPRINT_PLAN.md` §4): per-row LoRA routing inside each projection, per-job loss normalisation, per-adapter clipping and AdamW. When the deadline moved forward a day, it could not be built and verified in time, so this submission is the fallback: the base stays loaded, the training loop is lean, and each GPU runs one job at a time.

## Results

**Smoke test on Kaggle 2×T4** (the harness's quick check with its dummy baseline; its scores mean nothing):
- Service ready after 30 s.
- API checks: all pass.
- 14 of 14 jobs delivered, each trained in 1.3–4.3 s.
- All 14 adapters loaded with unmodified `PeftModel.from_pretrained`, and the quality step reported no failures.

**Official open-seed run:** see `stand-out/score.md` in the attached notebook's output. The full run was started shortly before the deadline, so its numbers are not copied here.

## Hypothesis table

| # | Hypothesis | How it was tested | Result (number) | Conclusion |
|---|---|---|---|---|
| 1 | A resident base with a lean training loop (no Trainer, logits only at answer positions) delivers every job and passes the API and adapter checks | Harness quick check on Kaggle 2×T4 | 14/14 delivered, API gate pass, 0 quality failures | Confirmed (on the smoke scale) |
| 2 | The same loop beats the baseline's on-time jobs per GPU-hour | Official harness, open seed (`score.md` in the notebook output) | Not available when this was written | Pending: see notebook output |
| 3 | Fast-first ordering inside each worker keeps fast jobs within their deadline under Burst | Burst fast-job p95 slowdown in `score.md` | Not available when this was written | Pending: see notebook output |
| 4 | A shared pass of several adapters raises Tiny throughput | Not tested: the shared pass was not implemented before the deadline | — | Not tested |

## Third-party code and licences

- [soup-cli](https://github.com/MakazhanAlpamys/Soup) 0.78.0: Apache-2.0 (formatting and label masks)
- [PyTorch](https://github.com/pytorch/pytorch): BSD-3-Clause
- [Transformers](https://github.com/huggingface/transformers): Apache-2.0
- [PEFT](https://github.com/huggingface/peft): Apache-2.0
- [Qwen3-0.6B](https://huggingface.co/Qwen/Qwen3-0.6B): Apache-2.0
- [Go](https://go.dev) standard library: BSD-3-Clause
