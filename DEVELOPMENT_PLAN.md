# Development plan for multi-user LoRA training

Build a single-machine service that trains independent LoRA adapters on a frozen `Qwen/Qwen3-0.6B`. Each Tesla T4 keeps one model replica in memory. Within each GPU pass, examples from several jobs share the base computation while each job trains only its own adapter. Success means delivering every adapter, passing the quality and isolation checks, and reaching an official score of at least 1.2 on two 15 GB T4s.

**Update, December 5, 2026:** the brief (`backend-brief-en.pdf`) and the official harness kit (`soup-backend-multi-lora/`) are now in the repository. No template notebook was supplied. [SPRINT_PLAN.md](./SPRINT_PLAN.md) holds the findings from the kit and the remaining schedule to the deadline. It replaces the dated sequence below. All four agents follow [the repository development rules](./AGENTS.md).

## Implementation status on December 2, 2026

**The first API milestone works end to end on Windows with two synthetic Python workers.** The live test starts the HTTP service on a private loopback port, waits for both children, submits a job, polls for two completed steps, downloads the two expected tar members, and shuts down both workers.

| Implemented | Evidence |
|---|---|
| Four Go endpoints, server-generated IDs and credentials, request validation, job state, and authenticated downloads | HTTP tests covered repeated client IDs, matching 404 responses on both protected routes, 16 invalid request cases, and 409 before publication. |
| Two supervised Python processes, length-prefixed JSON, bounded per-worker queues, and assignment by remaining logical steps | Tests checked worker readiness and startup failure, one dispatch to the expected worker, failure isolation, and continued progress on one worker while the other publishes. |
| Test-only Python worker that reports progress and atomically publishes a deterministic archive | Five Python subprocess tests covered valid jobs, malformed frames, invalid job data, and preservation of previously published archives. The fixture lives outside the solution directory. |
| Development and specialist checkpoints with testing instructions | Each of the five request lifecycle steps, four specialist assignments, and six dated milestones includes a method, prerequisites, and expected outcome. |

### Verification record

| Command | Observed local result |
|---|---|
| `go test -count=1 ./...` | Passed in 1.491 s. |
| `go test -count=1 -tags=integration -v ./...` | All 11 top-level tests passed, including the live HTTP test, in 2.407 s. |
| `go vet -tags=integration ./...` and `gofmt -l cmd/server` | Vet passed and the formatter listed no files. |
| `go build -o ../.local/multi-lora-linux-amd64 ./cmd/server` with `GOOS=linux`, `GOARCH=amd64`, and `CGO_ENABLED=0` | Cross-build passed. The binary has an x86-64 ELF header and is 10,095,452 bytes. Execution on Kaggle is pending. |
| `python -B -m unittest discover -s tests -p test_protocol_worker.py -v` | All five tests passed in 4.259 s with the existing CPython 3.15.2 interpreter. |

Go 1.27.4 ran from the ignored `.local/` directory. The Windows module archive was downloaded through Go's official module proxy. Its Go module checksum matched the checksum database entry for `golang.org/toolchain@v0.0.1-go1.27.4.windows-amd64` (`h1:tLK3KnnVRUBjaKWNbJBi6Ppj/FCxxprQS3RSbA41Zj8=`). No external Go or Python library is required for this milestone.

**Next checkpoint.** Connect one real training worker and verify a downloadable adapter with unmodified PEFT. The current tar proves transport and publication only. Official nested request fields, reference token masks, mixed-adapter updates, T4 performance, clean Kaggle startup, and the official score remain unverified. See the [local API guide](./solution/README.md) for commands and the provisional request shape.

## Architecture and ownership

| Proposed path | Build with | Responsibility |
|---|---|---|
| `solution/cmd/server/` | Go, `net/http`, `crypto/rand`, `os/exec` | Serve the four endpoints, validate requests, authorize reads, own public job state, assign jobs, and supervise worker processes. An in-memory registry guarded by a mutex is sufficient for one service process. |
| `solution/worker/data.py` | Python, Transformers tokenizer, reference fixtures from `soup-cli==0.78.0` | Apply the Qwen chat template, produce assistant-only labels, and build each job's seeded batches, including epoch remainders. |
| `solution/worker/train.py` | PyTorch, Transformers, PEFT, safetensors | Load the frozen model, route rows through trainable adapters, calculate losses, update independent optimizers, and export loadable weights. Use ordinary PEFT training as the single-job comparison. |
| `solution/worker/main.py` | Python standard library, PyTorch CUDA | Own one GPU and its assigned jobs. Form physical batches, enforce the memory budget, report completed steps, and publish archives. |
| `solution/run.sh` | Bash, Go binary, pinned Python dependencies and model revision | Start the entire service from a copied solution directory. Warm both workers and check offline loading before declaring readiness. |
| `tests/`, `submission.ipynb`, `writeup.md` | Go `testing/httptest`, pytest, Kaggle, official stand | Verify behavior, build the judged directory, retain open-seed outputs, and record measured trade-offs. Go unit tests also live alongside the Go code. |

### One job from request to download

1. **Accept.** Go listens on `127.0.0.1:8000`. On `POST /v1/jobs`, validate `job_id`, `tier`, `lora`, `train`, and `examples`. Return 400 for invalid input. For each accepted request, create a fresh server ID, bearer token, and `queued` record. Return 200 with the ID, token, tier, and estimated Unix deadline. Repeated client IDs produce independent jobs.

   **Testing.** Locally, send two valid requests with the same client ID, then an invalid request. Expect 200 for both valid requests, distinct IDs and tokens, and 400 for the invalid request. Cross-check nested input fields and timestamp types against the official client when available.

2. **Assign.** Go chooses the worker with the lowest estimated outstanding training time and sends the payload once. Use length-prefixed JSON over each child's stdin/stdout, with diagnostic logs on stderr. Keep credentials in Go and user examples out of logs. The worker signals when training starts and Go records `running`.

   **Testing.** With two local simulated workers, hold their start signals and count dispatches. Verify one dispatch per accepted job, the expected worker assignment under unequal load, and a `queued` to `running` transition only for the job whose worker signaled.

3. **Train.** The worker tokenizes examples and mixes rows from admitted jobs in a shared forward/backward pass. It reports the absolute completed step count and loss after each individual optimizer step. Go applies progress monotonically. `GET /v1/jobs/{id}` serves status, done and total steps, loss, and completion time.

   **Testing.** Locally, poll before and after a simulated completed step and replay its progress event. The count must increase once. On a deterministic training fixture, compare actual optimizer updates and reported steps, including each epoch's remainder. On T4, instrument the pass to observe rows from multiple jobs executing together.

4. **Publish.** The worker writes a tar to a temporary file in a private, server-generated job directory, closes it, and atomically renames it on the same filesystem. The tar contains exactly `adapter_config.json` and `adapter_model.safetensors` at its root. Only then does Go record `done` and `done_at`. Go records `failed` on terminal errors and reaps child processes on shutdown.

   **Testing.** Pause a simulated worker after the last optimizer step and before publication. The authorized client should still see an unfinished status and a 409 download. Publish the complete archive and signal completion. The first observed `done` must already permit a complete download. Inject a terminal worker failure separately and observe `failed`.

5. **Download.** Both job-specific GET endpoints check ownership first. Unknown IDs and missing, wrong, or cross-job tokens get the same 404 response. An authorized download gets 409 while unfinished. `GET /v1/stats` returns ready counters once both workers can train. Measure delivery through the client's successful download.

   **Testing.** Exercise both GET routes for each ownership case and compare status, content type, and body. Hold back the second worker's readiness signal, then release it and verify that stats first reports ready after both initialize. Inspect the downloaded tar with a standard tar reader. For a trained model, additionally extract it and load it with unmodified PEFT.

### Shared training and isolation

- **Per-job state.** Create fresh LoRA weights and a separate RNG, data cursor, gradients, and AdamW state per request. Honor rank 4–64, alpha, targets, seed, max length, epochs, batch size, and constant learning rate. Start with fp16 base weights and fp32 adapter weights and optimizer state. Match PEFT initialization, zero dropout, and alpha/r scaling.

  **Testing.** Create two same-seed adapters, change one, and compare the other adapter's parameters, optimizer state, and data cursor against its initial snapshot.

- **Forward and backward.** Use one right-padded row per example, with attention and label masks. In each targeted projection compute the frozen linear output once across the rows. Group row indices by job, compute the relevant LoRA residual, and add it back at those indices. Keep autograd active through frozen layers so early adapters receive gradients. Support q/v, all attention projections, and all requested linear projections.

  **Testing.** On a deterministic model compare solo and mixed gradients at the first and last targeted layers. Count the distinct adapters in the physical pass and check the frozen base before and after.

- **Step accounting.** A logical step is one job's requested batch, including a smaller final batch in each epoch. Before splitting it into physical passes, count all supervised shifted target tokens. Divide each chunk's summed cross-entropy by that job's full-step count. Sum these contributions across jobs for backward. After accumulation, clip each participating adapter's gradient norm at 1.0 and step its AdamW once with betas (0.9, 0.999), epsilon 1e-8, and weight decay 0.01. Inactive adapters keep their weights and optimizer state. Check fully truncated examples against the reference before choosing their handling.

  **Testing.** Split a logical batch with unequal answer lengths into two chunks. Compare its loss and parameter update to the unsplit batch. Repeat across two epochs with a remainder at each boundary.

- **Retry boundary.** Start each group of logical steps with saved example indices and RNG state. Finish all its forward/backward chunks and gradient checks before any optimizer update. On an out-of-memory error during accumulation, clear that group's gradients, restore the cursors and RNG, and replay with a smaller physical batch. Advance counters only after each optimizer returns. A failure during an optimizer update makes that job's state uncertain. Surface the failure and exclude it from replay to prevent a double update.

  **Testing.** Inject an error during accumulation and compare the retried job with an uninterrupted run. Inject a separate optimizer failure and verify the uncertain step is never replayed.

### Scheduling on two T4s

Go assigns a job to one worker for its lifetime. Each worker reconsiders its queue between groups of logical steps. Start with tier, estimated step duration, and time since last service. Admit newly arrived fast jobs at the next boundary and promote aging batch jobs. Measure fast-job wait alongside the longest gap between steps for batch jobs. Include queueing and export in deadline estimates using service observations.

Keep queued examples and inactive job state on the host. Limit resident adapters and padded tokens per physical pass using measured peak CUDA memory, leaving headroom for backward and optimizer state. Admit the largest supported job by splitting its logical batch across passes. Calibrate with the longest sequences and largest target set on a real T4. Track host RAM against the roughly 30 GB machine limit. Start with simple padded batches and test length bucketing only after the mixed-row implementation passes equivalence tests.

**Testing.** Use controlled worker queues locally to check assignment and readiness. On T4 ×2 measure the longest batch-job wait, fast-job p95 slowdown, peak CUDA allocation, and successful delivery under Burst and Mixed.

## First API assignments

1. **Lead.** Define framed events, wire the listener to two child processes, and handle cancellation and worker exit.

   **Testing.** Run the live integration test with an existing Python interpreter. Require both readiness events, successful submission, an authenticated tar download, and bounded shutdown.

2. **Go specialist.** Implement the four HTTP routes, job registry, and bearer-token checks.

   **Testing.** Run the Go handler tests. Reject malformed requests before dispatch and ensure a failed handoff creates no publicly counted job.

3. **Python specialist.** Build a test-only process that speaks the worker protocol and publishes a synthetic archive. Keep it outside the submitted solution.

   **Testing.** Run the Python protocol tests. Check complete and truncated frames, independent job directories, deterministic tar contents, and preservation of an existing archive.

4. **Evaluation specialist.** Exercise the public contract independently with controlled worker events.

   **Testing.** Check readiness with zero, one, and two workers. Compare unauthorized responses on both job routes, then verify the authorized download on both sides of publication.

See [local API usage and verification](./solution/README.md) for the run and test commands.

## Implementation sequence

Dates use UTC+5. The lead owns cross-component decisions and startup, the Go specialist owns HTTP and job state, the Python specialist owns training and export, and the evaluation specialist owns independent acceptance tests and submission packaging. Each checkpoint below describes planned work.

### Dec 1 · Contract and startup

The lead defines the Go–Python message framing, job and worker events, and progress/publication ordering. The Go specialist implements the HTTP lifecycle against a simulated worker. The Python specialist implements the corresponding worker-side boundary. Evaluation prepares independent HTTP checks. When the kit arrives, inspect brief §§1–5, `contest.json`, `reference.json`, `stand_quality.py`, `run_stand.sh`, the generator, client, and template. Reconcile fields, timestamps, polling, paths, and launch behavior.

#### Testing

From the Go module, run `go test ./...` with an approved Go toolchain and repository-local caches and temporary paths. Exercise all five lifecycle checks above using simulated events. Exchange a complete job and worker events across the real protocol, including fragmented frames and a premature EOF. Expect correct framing, bounded failure, and no premature readiness. On the approved clean Kaggle image, verify the Go build and PyTorch/Transformers/PEFT versions and reproduce or rule out the flagged torchao issue. Record any specific Go build or startup failure before considering FastAPI.

### Dec 2 · Single-job reference

The Python specialist implements reference formatting, seeded epoch batches, ordinary PEFT training, and adapter export. The lead connects the trainer to Go. Evaluation submits a real job using the client and downloads the archive.

#### Testing

Use a local deterministic fixture of five examples, batch size two, and two epochs. Expect six optimizer updates, including the fifth example in each epoch's final batch. With the approved tokenizer and `soup-cli==0.78.0`, compare token IDs and labels for optional input, the assistant header, empty think block, answer, end marker, truncation, and padding. With the model and PEFT available, reload the downloaded adapter through `PeftModel.from_pretrained`. Verify the exact request against the official client when supplied.

### Dec 3 · Shared-step correctness

The Python specialist implements mixed-row projection routing, per-job normalization and clipping, gradient accumulation, and retry boundaries. Evaluation runs each fixture solo and with a neighbor. The lead reviews loss accounting and failure behavior before enabling scheduling changes.

#### Testing

On a small deterministic model, compare losses, gradients, and one-step parameter deltas across ranks, target sets, batch sizes, and answer lengths. Use tolerances justified by the measured precision, then repeat after changing only the neighbor's data. Verify that the frozen base and inactive adapter stay unchanged and earlier targeted layers receive gradients. Force a retry before the optimizer update and compare counts and weights with an uninterrupted run. On T4, repeat in fp16 and count distinct adapters per actual forward/backward pass.

### Dec 4 · Two GPUs and first official run

The Go specialist balances work across GPUs. The Python specialist schedules batches at step boundaries under a memory budget. The lead integrates both workers and measures queue wait, training, publication, and download separately. Evaluation runs the open seed once both workers pass correctness checks.

#### Testing

With official assets and T4 ×2, run the stand using the command below. Verify real training on both devices and collect all four scenario scores, peak memory, fast-job p95 slowdown, and a delivery record for every job. Compare fast-job wait and the longest interval between steps for batch jobs. Choose the first performance change using the observed bottleneck.

### Dec 5 · Performance experiments

The lead chooses one variable per comparison. Go and Python specialists adjust assignment or physical batching as appropriate. Evaluation keeps the seed and other settings fixed and records rejected experiments as well as adopted changes.

#### Testing

On T4 ×2 with the official kit, compare shared and solo execution in Tiny, length bucketing on and off in Mixed, and tier priority on and off in Burst. Check Steady for regressions. For each pair record on-time deliveries, elapsed time, rate per GPU-hour, quality, and isolation. Use the same final service policy for checks and normal jobs.

### Dec 6 · Clean rerun and handoff

Evaluation packages the notebook and writeup. The lead freezes the chosen source and has the notebook rebuild the solution directory from scratch. Reserve about 40 minutes per full harness run plus time for investigation before **21:00 UTC+5**.

#### Testing

In the authorized clean Kaggle environment, launch a fresh copy of the judged directory, time readiness, and repeat the official stand. Confirm the five-minute startup limit, all acceptance thresholds below, and retained stand output. The lead checks the writeup against actual run records and hands the notebook, results, and draft to the participant for submission.

## How to verify the finished project

- **Local.** Run `go test ./...` from the Go module and `python -m pytest tests` from the repository root. Use a small CPU model for deterministic routing, loss, retry, and isolation checks. Repeat numerical comparisons on T4 fp16 before making performance claims.
- **Kaggle.** Configure the template for T4 ×2, internet enabled during setup, and the official kit attached. Embed the source or clone a verified commit. Build `/kaggle/working/solution` and retain all required startup assets. On a clean copy, time `bash run.sh` through readiness, including dependency preparation, model loading, and warmup. The limit is five minutes. After readiness both workers load assets offline and the running service makes no outbound calls or harness reads.
- **Official results.** From the kit directory run `bash run_stand.sh /kaggle/working/solution /kaggle/working/stand-out`. Preserve the output in the notebook. Deliver every adapter, including late jobs. The target is a geometric mean of at least 1.2 across the four scenario rates relative to baseline. Mean validation-loss increase must be ≤0.01 in each scenario and ≤0.10 for every adapter. Check secret-phrase neighbor tolerance ≤0.03, intended improvement >1.0, and random-neighbor loss change ≤0.03.
- **Writeup.** Explain the measured trade-offs, include third-party links and licences, and use the columns `# | Hypothesis | How it was tested | Result (number) | Conclusion`. Mark unrun experiments pending. Include implementation paths, commands actually executed, results, and remaining submission actions.

Single-job training can begin once the model and compatible ML dependencies are available. Use the brief, harness kit, and template notebook to validate that implementation against the official client and formatter.
