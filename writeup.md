# Multi-LoRA backend: resident base, lean per-job training

The attached notebook builds the solution in `/kaggle/working/solution` and runs the official harness on the open seed. On that run the service scored **1.346** (pass threshold 1.2) with every gate passing. The full results are below and in the notebook output (`stand-out/score.md`).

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

**Official open-seed run on Kaggle 2×T4** (`run_stand.sh`, notebook version 1, 33 min 53 s, `stand-out/score.md`):

- **Score 1.346**, the geometric mean of the four ratios below. The pass threshold is 1.2: **passed**.
- **Gates:** API, quality, isolation and all four scenarios pass.
- **Startup:** ready after 30 s.
- **Tie-break:** mean fast-job p95 slowdown is 3.724.

| Scenario | In SLA | Done | GPU-h | In SLA per GPU-h | Baseline | Ratio | Fast slowdown p50 / p95 | Batch max wait, s | Mean / max Δ loss |
|---|---|---|---|---|---|---|---|---|---|
| Steady | 40/40 | 40 | 0.153 | 261.7 | 182.1 | 1.437 | 1.04 / 2.31 | 76 | -0.0006 / 0.0208 |
| Burst | 48/56 | 56 | 0.234 | 205.1 | 114.9 | 1.785 | 1.23 / 2.36 | 421 | 0.0010 / 0.0233 |
| Hetero | 29/30 | 30 | 0.200 | 145.3 | 128.5 | 1.131 | 1.02 / 8.06 | 136 | -0.0019 / 0.0240 |
| Tiny | 60/60 | 60 | 0.175 | 343.1 | 302.8 | 1.133 | 1.43 / 2.17 | 168 | -0.0004 / 0.0438 |

- **Quality:** the mean validation-loss change against the baseline is between -0.0019 and 0.0010 in every scenario (the limit is 0.01). The worst single adapter is 0.0438 (the limit is 0.10).
- **Isolation:** training the secret-phrase adapter moved its neighbours' phrase loss by at most 0.0003 (limit 0.03). The intended adapter lowered it from 7.31 to 1.17 (it must improve by more than 1.0). Swapping a neighbour's data for random text changed the repeated job's loss by 0.0003 (limit 0.03).

The Kaggle writeup was submitted while this run was still going, so its copy marks these numbers as pending. This file was updated afterwards from the notebook output.

## Hypothesis table

| # | Hypothesis | How it was tested | Result (number) | Conclusion |
|---|---|---|---|---|
| 1 | A resident base with a lean training loop (no Trainer, logits only at answer positions) delivers every job and passes the API and adapter checks | Harness quick check, then the full open-seed run, on Kaggle 2×T4 | Quick check 14/14 delivered. Full run 186/186 delivered; API, quality and isolation gates pass | Confirmed |
| 2 | The same loop beats the baseline's on-time jobs per GPU-hour | Official harness, open seed (`score.md` in the notebook output) | Score 1.346; ratio 1.131–1.785 in all four scenarios | Confirmed |
| 3 | Fast-first ordering inside each worker keeps fast jobs within their deadline under Burst | Burst row of `score.md` | 48/56 in SLA. Fast p95 slowdown 2.36, under the 3× fast deadline. Longest batch wait 421 s against a 360 s deadline | Supported for fast jobs. Batch jobs miss under Burst |
| 4 | A shared pass of several adapters raises Tiny throughput | Not tested: the shared pass was not implemented before the deadline | — | Not tested |

## Third-party code and licences

- [soup-cli](https://github.com/MakazhanAlpamys/Soup) 0.78.0: Apache-2.0 (formatting and label masks)
- [PyTorch](https://github.com/pytorch/pytorch): BSD-3-Clause
- [Transformers](https://github.com/huggingface/transformers): Apache-2.0
- [PEFT](https://github.com/huggingface/peft): Apache-2.0
- [Qwen3-0.6B](https://huggingface.co/Qwen/Qwen3-0.6B): Apache-2.0
- [Go](https://go.dev) standard library: BSD-3-Clause
