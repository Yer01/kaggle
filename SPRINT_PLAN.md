# Final sprint plan: Dec 5 → Dec 6, 21:00 UTC+5

This plan replaces the dated schedule in [DEVELOPMENT_PLAN.md](./DEVELOPMENT_PLAN.md). The architecture and testing rules there still apply. Everyone working on the repo follows [AGENTS.md](./AGENTS.md).

**Deadline:** writeup with the notebook attached, saved before **6 December 2026, 21:00 UTC+5**. The latest notebook version saved before then is the one scored.

## 1. Where things stand (Dec 5, afternoon)

**Working and tested:** the Go service in `solution/cmd/server/` (four endpoints, tokens, matching 404s, 409 before publication, atomic publication), supervision of two Python worker processes, and a fake worker in `tests/fixtures/` that does no training.

Checks run on Dec 5 on the Windows machine, all passing:

| Command (from `solution/` unless noted) | Result |
|---|---|
| `go test -count=1 ./...` | ok |
| `go test -count=1 -tags=integration -v ./...` | 11 of 11 tests pass (needs `MULTILORA_TEST_PYTHON` set to a real interpreter, not the Windows Store `python` stub) |
| `go vet -tags=integration ./...` and `gofmt -l cmd/server` | clean |
| `python -B -m unittest discover -s tests -p test_protocol_worker.py` (repo root) | 5 of 5 pass |

**Blocker:** the server uses the wrong request field names, so every official job gets 400.

| Brief and harness | Code ([api.go](./solution/cmd/server/api.go)) |
|---|---|
| `lora.targets` | `target_modules` (line 67) |
| `train.max_len` | `max_length` (line 74) |

This was confirmed on a running server: the brief's example body got 400, and the same body with the repo's names got 200.

**Not started:** the Python training worker, `run.sh`, the Kaggle notebook, the writeup and the hypothesis table.

**Also to fix:** worker stderr is thrown away ([workers.go:185](./solution/cmd/server/workers.go)), so a crash in the trainer would leave nothing in the harness's `solution.log`.

## 2. Inputs in the repo

- `backend-brief-en.pdf`: the brief. The copy inside the kit has the same content in a different layout.
- `soup-backend-multi-lora/`: the official harness kit. `soup-backend-multi-lora.zip` holds the same 11 files.

| Kit file | What it does |
|---|---|
| `README.md` | How to run. Install with `pip install 'soup-cli[train]==0.78.0'`, then `pip uninstall -y torchao` on Kaggle. |
| `contest.json` | All thresholds: batch window 360 s, fast deadline max(60 s, 3 × baseline), quality +0.01 mean / +0.10 per adapter, isolation 0.03, canary learned > 1.0, pass score 1.2, timeouts. |
| `run_stand.sh` | Full run. Starts `bash run.sh` in its own process group, waits up to 300 s for `GET /v1/stats` = 200, runs load and isolation, kills the group (TERM, then KILL after 5 s), then evaluates. `run.sh` output goes to `<out>/solution.log`. |
| `stand_drive.py` | Sends jobs at their arrival times, polls every 0.25 s, downloads adapters, runs the API checks. |
| `stand_quality.py` | Loads every adapter with PEFT and computes loss on its 32 held-out examples against the baseline. |
| `stand_isolation.py` | Canary and garbage-neighbour checks, two rounds of batch jobs at t=0. |
| `stand_score.py` | Geometric mean of the four ratios. 0 if the API, quality or isolation gate fails. |
| `soup_ref.py` | Scenario generator, how the baseline was trained, and the evaluation code shared by the other scripts. |
| `reference.json` | Baseline for the open seed: arrival, training time and losses for each of 186 jobs, plus each scenario's denominator. |
| `fake_ref.py` | Dummy baseline for a quick end-to-end check. Its scores mean nothing; it only checks the API and adapter format. |

The running service must never read the kit (brief §5.3). Only tests, the notebook and the harness may use it.

## 3. What the kit tells us

1. **Exact request body** (`stand_drive.job_body`): `job_id` (random 12-character hex), `tier`, `lora: {r, alpha, targets}`, `train: {lr, epochs, batch_size, max_len, seed}`, `examples`. Each example has `instruction` and `output`; `input` is present only when the Dolly context is non-empty.
2. **The API gate** (`stand_drive.api_checks`) fails the whole score unless all of these hold:
   - POST returns `job_id`, `token`, `tier` and `deadline`.
   - The adapter returns 409 before it is ready (200 is also accepted if it is already done).
   - A wrong token, a missing token and an unknown job each get 404.
   - Tier `premium` gets 400, and an example without `output` gets 400.
   - `/v1/stats` returns 200.
   - Status contains all five keys (`null` values are allowed).
   - The finished tar holds exactly the two regular files.

   The server already does all of this once the field names are fixed.
3. **How the baseline trains** (`soup_ref.soup_yaml`): `soup train` with the Hugging Face Trainer, `adamw_torch`, constant schedule, no warmup, LoRA dropout 0. Micro-batches are capped at batch size × max_len ≤ 2048 tokens, with gradient accumulation. The base runs in fp16; LoRA weights and optimizer state are fp32.
4. **How quality is evaluated** (`soup_ref.eval_worker`): fp16 base on CUDA under autocast, labels from soup-cli's `build_assistant_only_labels(messages, tok, max_length=max_len)`, loss = CE(logits[:, :-1], labels[:, 1:]) summed over answer tokens / answer-token count. The delta is compared with the mean of the baseline's runs. Runs of the same seed agree to about 1e-4; changing only the seed moves a job's loss by up to about 0.02 (for example job `st-00`: 1.048 vs 1.066). The per-scenario mean must stay ≤ +0.01, so training must have no systematic bias.
5. **Isolation** (`stand_isolation.py`):
   - Round 1 has six batch jobs at t=0: A (the canary), N0–N2, P and Q.
   - Round 2 repeats N0–N2 and P with the same data and seed, and replaces Q's data with random tokens.
   - All isolation jobs use r 16, all linear layers, 96 examples, batch size 8, max_len 512 and lr 2e-4: 12 steps each.
   - P's validation loss may move at most 0.03 between the rounds, and a seed change alone moves it about 0.02. So each job's LoRA initialisation and example order must come only from that job's seed, never from shared random state.
   - `suspect_reuse` flags any round-2 repeat that finishes in under 25% of the fastest round-1 time. Never cache results.
6. **Where the score comes from** (computed from `reference.json`):

   | Scenario | Baseline makespan | Makespan needed for ratio 1.2 (all on time) | Last arrival | Total baseline work |
   |---|---|---|---|---|
   | Steady | 395 s | ≤ 330 s | 223 s | 752 s |
   | Burst | 564 s (36 of 56 on time) | all 56 on time by 360 s gives **2.44×** | 275 s | 1127 s |
   | Mixed (`hetero`) | 420 s | ≤ 350 s | 334 s | 789 s |
   | Tiny | 357 s | ≤ 297 s | 156 s | 704 s |

   - **Burst is the main lever.** Each GPU gets about 564 s of baseline-speed work at t=0 and has a 360 s window, so we need roughly 1.6× the baseline's per-GPU speed.
   - **Order matters.** Even sharing across all ~25 jobs on a GPU would finish them together and late. Run them earliest deadline first and least remaining work first.
   - **Mixed has almost no headroom**, because its last job arrives at 334 s.
   - **Realistic target:** Burst 2.0, Tiny 1.4, Steady 1.2, Mixed 1.0 gives a geometric mean of about **1.35**.
7. **Environment** (PyPI metadata of `soup-cli==0.78.0`):
   - Licence Apache-2.0 (source: https://github.com/MakazhanAlpamys/Soup).
   - Python `>=3.11,<3.14`.
   - The `train` extra needs `transformers>=5.16.1,<6`, `peft>=0.20.0,<1`, `torch>=2.6.0`, `trl>=0.29,<1`, `accelerate`, `datasets`, `bitsandbytes`.
   - The harness calls plain `python`, so anything `run.sh` installs also changes the evaluator's environment. `run.sh` must pin **exactly** the versions that `soup-cli[train]==0.78.0` resolves to on the Kaggle image.
8. **Disk:** the harness extracts every adapter under the results folder in `/kaggle/working` (20 GB limit). At r 16 on all linear layers an fp32 adapter is about 40 MB (estimated from the model's dimensions), and about 200 adapters come to about 8 GB. Our own adapter store must live outside `/kaggle/working`, for example `/tmp/multilora`.

## 4. Design

**Go service (keep).** It owns HTTP, tokens, job state, assignment to a GPU worker, and supervision. Keeping it separate means the harness's frequent polling (every 0.25 s for up to 56 jobs) never competes with the Python training loop. The notebook builds a Linux binary into the solution folder, so `run.sh` does not need Go. The Go-to-Python protocol stays as described in [solution/README.md](./solution/README.md): `ready`, `submit`, `started`, `progress`, `published`, `failed`.

**Python worker, one per GPU (new, `solution/worker/`):**

| File | Responsibility |
|---|---|
| `protocol.py` | Length-prefixed JSON frames on stdin/stdout (same format as the fake worker). A reader thread queues new jobs while training runs. |
| `data.py` | Formatting and labels by calling soup-cli's `format_to_messages(row, "alpaca")` and `build_assistant_only_labels(messages, tok, max_length=max_len)`. The example order of every epoch comes from a generator seeded by the job's seed. |
| `lora.py` | A wrapper around each targeted linear layer. It computes the frozen fp16 output once for all rows, then adds each job's `B(A(x)) * alpha / r` only on that job's contiguous row range. A job that does not target a layer is skipped there. Weights are fp32, initialised like PEFT (A Kaiming-uniform with a = √5, B zero) from the job's own `torch.Generator`. Also exports to PEFT format. |
| `trainer.py` | Builds passes, computes loss, runs the optimizers, and schedules jobs. |
| `main.py` | Entry point: loads the model on its GPU, warms up with one pass, sends `ready`, then loops. |

How a pass works:
1. **Choose jobs.** Fast jobs first, then batch jobs by deadline (arrival + 360 s) and least remaining work. Add jobs until a token budget and an adapter cap are reached; set both from peak-memory measurements on a T4.
2. **Build rows.** Each chosen job contributes its next logical step (batch-size examples, the last step of an epoch takes the remainder) or one chunk of it. Rows are right-padded and sorted by length.
3. **Forward.** Logits are computed only at answer positions. The 152k-word vocabulary output layer is about a quarter of the forward compute and the largest activation. Cross-entropy runs in fp32.
4. **Loss.** Each job's contribution is its summed token loss divided by the answer-token count of its whole logical step, then multiplied by that job's own fp16 loss scale. The contributions are summed and one backward pass runs.
5. **Update.** For each job whose logical step is complete: unscale, check for inf/NaN, clip that adapter's gradient norm to 1.0, then step its own `torch.optim.AdamW` (betas 0.9/0.999, eps 1e-8, weight decay 0.01, constant lr). If a step overflowed, lower that job's scale and redo the step; never skip it, because the brief requires every step. Jobs that are not stepping keep `grad = None`, so they get no update and no weight decay.
6. **Report.** Send `progress` with the absolute step count and loss after each optimizer step.
7. **Publish.** Write `adapter_model.safetensors` (PEFT key names, `base_model.model.model.layers.N.<module>.lora_A.weight` / `lora_B.weight`) and `adapter_config.json` (from `peft.LoraConfig(...).to_dict()`) into a tar of exactly those two files, then rename it into place atomically and send `published`.

**`solution/run.sh` (new):**
1. `pip install` the exact pinned versions, then `pip uninstall -y torchao`.
2. Download the model at a pinned revision with `snapshot_download`.
3. Export `HF_HUB_OFFLINE=1`, `TRANSFORMERS_OFFLINE=1` and `PYTORCH_CUDA_ALLOC_CONF=expandable_segments:True`.
4. `exec` the Go binary with `-worker-script worker/main.py -artifact-root /tmp/multilora`.

Readiness comes only after both workers have loaded the model and finished the warm-up pass.

**Notebook (`submission.ipynb`, new):**
1. Installs `soup-cli[train]==0.78.0` and removes `torchao`.
2. Downloads Go from go.dev and checks its SHA-256.
3. Builds the solution into `/kaggle/working/solution`.
4. Runs `bash run_stand.sh /kaggle/working/solution /kaggle/working/stand-out` from the attached kit.

## 5. Steps

Each step ends with a **Testing** check. Record results only after running them.

### Step 0 · Fix the API and logging (by Dec 5, 16:00)

Rename the fields to `targets` and `max_len` in `api.go`, the Go test fixtures and `solution/README.md`. Forward worker stderr to the service log, and make sure the worker never prints tokens or example text. Make the adapter-store path configurable.

**Testing.** Add a Go test that posts the kit's exact body shape (copied from `stand_drive.job_body`, including an example without `input`). It must give 400 before the fix and 200 after. Also run the API-gate cases from section 3.2 as Go tests. Re-run the full Go and Python suites, `go vet` and `gofmt`.

### Step 1 · Worker: formatting, shared-pass trainer, export (by Dec 5, 23:30)

Implement `solution/worker/` as described in section 4.

**Testing** (unittest files under `tests/`; needs torch, transformers, peft and soup-cli):
- **Labels:** our `input_ids` and `labels` equal soup-cli's for examples with and without `input`, and for an answer truncated by `max_len`.
- **Step count:** 5 examples, batch size 2, 2 epochs gives exactly 6 optimizer steps, and the 5th example is in each epoch's last step.
- **Shared equals solo:** on a small fp32 model, two jobs with different ranks, targets, batch sizes and answer lengths give the same loss, gradients and one-step update whether trained alone or together (tolerance about 1e-5). Repeat on the real model in fp16 with a tolerance justified by measurement.
- **Neighbour change:** changing only the neighbour's data leaves the other job's update unchanged, and the frozen base weights are bit-identical before and after.
- **Chunking:** a logical step split into two chunks gives the same update as the unsplit step.
- **Export:** `PeftModel.from_pretrained` loads the exported adapter with no missing or unexpected keys, and its logits match the trainer's within fp16 tolerance.
- **Determinism:** the same job and seed with a different neighbour produce the same first-step weights.

### Step 2 · `run.sh`, notebook, first Kaggle runs (by Dec 6, 10:00)

Write `run.sh` and `submission.ipynb`. On Kaggle (T4 ×2, internet on, kit attached as input): first record `pip freeze` after installing soup-cli and copy the exact pins into `run.sh`. Then run the quick check (`fake_ref.py`, then `stand_drive.py --quick` and `stand_quality.py --quick`). Then one full `run_stand.sh` (about 40 minutes).

**Testing.**
- `ready.txt` shows readiness under 300 s from a fresh session.
- The quick check's `api_checks.pass` is true.
- In the full run, `score.json` shows every gate true, every job reaches `done`, there are no quality failures, and isolation passes.
- `solution.log` contains no example text or tokens.

The goal is a valid non-zero score by Dec 6 morning.

### Step 3 · Measure and tune (by Dec 6, 17:00)

Change one factor per full run, with 2–3 full runs at most. Candidates, in order of expected value:
1. Token budget and adapter cap per pass (Burst and Tiny).
2. Deadline-first ordering vs even sharing (Burst).
3. Length sorting (Mixed).
4. fp16 adapter export (smaller files and faster downloads).

Record every result, kept or rejected, in section 9.

**Testing.** Compare `score.md`, peak `torch.cuda.max_memory_allocated` per GPU, each scenario's mean quality delta, and the longest batch wait.

### Step 4 · Freeze, clean rerun, writeup (by Dec 6, 20:00)

Freeze the code at a commit. Re-run the notebook from a fresh session. Draft `writeup.md`: how the service works, the hypothesis table, and third-party links and licences (soup-cli Apache-2.0, PyTorch, Transformers, PEFT). The participant saves the notebook version and submits before 21:00; that leaves an hour of buffer.

**Testing.** The clean rerun's `score.md` matches the previous run's gates. Every number in the writeup traces back to a saved run output.

## 6. Fallback

If shared training is not correct by Dec 6, 08:00, run the same code with one job per pass. That still meets the rules and keeps the speed of the lean training loop (logits only at answer positions, no Trainer overhead). It loses most of the Tiny gain, though, and shared training is the stated point of the task (brief §1). Record the decision in the hypothesis table.

## 7. Risks

- **fp16 overflow in Qwen3 activations.** The per-job loss scale and redo-on-overflow are designed for it; check on T4 early.
- **T4 memory.** Logits at answer positions only, a measured token budget, and the allocator setting above.
- **`run.sh` install time** within the 5-minute readiness limit on a clean machine. Time it in Step 2.
- **Kaggle weekly GPU quota and session limits.** Check the remaining quota before Step 2. Each full harness run takes about 40 minutes plus setup.
- **A worker crash fails all of its jobs, and the score becomes 0.** Catch CUDA out-of-memory errors and retry with smaller chunks before any optimizer update.

## 8. Open decisions (recommendation first)

1. **Where to run correctness tests.** On a machine with a CUDA GPU, use a repo-local Python 3.12 environment in `.local/venv` with torch, transformers, peft and soup-cli. The Dec 5 Windows machine has a GTX 1630 with 4 GB: the same generation as a T4 and also without bf16. The alternative is running every ML test on Kaggle. Installing dependencies needs the participant's approval under AGENTS.md §7.
2. **How the notebook gets the code.** Recommended: clone this repo at a pinned commit, which needs a public repo or a token in the notebook. Otherwise, embed the sources in the notebook.
3. **Who runs Kaggle.** Either the participant runs the notebook and shares `score.md` and `solution.log`, or an agent runs it with the Kaggle CLI using the participant's API token. That is an external environment and needs explicit authorisation.

## 9. Hypothesis table (draft, nothing measured yet)

| # | Hypothesis | How it was tested | Result (number) | Conclusion |
|---|---|---|---|---|
| 1 | Training several adapters in one pass raises Tiny throughput over one job per pass | Tiny scenario, adapter cap 1 vs measured cap, same seed | pending | pending |
| 2 | Logits only at answer positions cut step time and peak memory without changing loss | Same job, both modes: step time, peak memory, loss | pending | pending |
| 3 | Deadline-first ordering puts more Burst jobs on time than even sharing | Burst, both orderings | pending | pending |
| 4 | Sorting rows by length reduces padding and Mixed makespan | Mixed, sorted vs arrival order | pending | pending |
| 5 | fp16 adapter export does not move validation loss and speeds up delivery | Quality delta and download time, fp32 vs fp16 | pending | pending |

## 10. Setting up on another machine

`.local/` is git-ignored, so toolchains and caches do not travel with the repo.

1. Clone the repo and check out `feat/multi-lora`. Make sure `soup-backend-multi-lora/` is present: commit it or copy it over, because the tests and notebook need it.
2. **Go 1.22 or later** (Dec 5 used 1.27.4). Download from https://go.dev/dl/ into `.local/` and verify its SHA-256 against the listing. Keep caches in the repo:

   ```sh
   export GOCACHE="$PWD/.local/go-cache" GOPATH="$PWD/.local/go-path" GOTMPDIR="$PWD/.local/go-tmp" \
          GOTELEMETRY=off GOTOOLCHAIN=local
   ```

   On Windows, use the PowerShell block in [solution/README.md](./solution/README.md).
3. **Python 3.11–3.13** (soup-cli does not support 3.14+). Use a venv in `.local/venv`. Install ML packages only after approval (section 8, decision 1).
4. **Checks**, from `solution/`:

   ```sh
   export MULTILORA_TEST_PYTHON="$(command -v python3)"
   go test -count=1 ./...
   go test -count=1 -tags=integration ./...
   go vet -tags=integration ./...
   gofmt -l cmd/server
   ```

   From the repo root: `python -B -m unittest discover -s tests -v`.
5. **Linux binary for Kaggle**, from `solution/`:

   ```sh
   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o ../.local/multi-lora-linux-amd64 ./cmd/server
   ```
