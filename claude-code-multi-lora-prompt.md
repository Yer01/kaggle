# Claude Code project prompt — Cheap Fine-Tuning of Many LoRAs

Act as my backend and ML systems engineer for the Soup Kaggle competition. I am the sole participant. Design, implement, and test a service that trains independent LoRA adapters for many users on one frozen Qwen/Qwen3-0.6B model. Give me a short architecture and implementation plan first, then carry it out in this repository. Keep design decisions simple enough that I can explain them to the jury. Prepare the submission materials locally. I will review and submit them.

## Objective and sources

The baseline queues jobs and trains one adapter at a time per GPU. Our service must keep the base resident, train different users’ adapters together in real shared GPU passes, and deliver more jobs on time per GPU-hour. The target is an official score of at least 1.2 with every quality, isolation, and delivery requirement satisfied. Hardware is a clean Kaggle machine with two Tesla T4 GPUs, 15 GB each, and about 30 GB host RAM. Deadline is 6 December 2026, 21:00 UTC+5 (16:00 UTC).

Start by reading repository instructions, inspecting existing files, and locating the supplied `backend-brief-en.pdf`, harness kit, and template notebook. Use the brief §§1–5 for the rules. Inspect `contest.json`, `reference.json`, `stand_quality.py`, `run_stand.sh`, and the actual request generator and client where available. Verify paths, types, timestamps, and the launch lifecycle against the kit. If the kit is missing, identify what I need to attach and continue independent implementation and synthetic tests. Only the development and notebook evaluation processes may inspect the kit. Keep the running service independent of it. The official competition page is https://www.kaggle.com/competitions/soup-backend-multi-lora.

## Stack and architecture

Use **Go** for the HTTP service, request validation, token authorization, job registry, queueing, and assignment to workers. Use **Python** for tokenization, PyTorch autograd/CUDA, Transformers, PEFT-compatible LoRA training and export, and safetensors. Use Go’s standard library where practical. If the clean Kaggle environment makes the Go component impractical, demonstrate the specific build, startup, or integration problem and use a Python API such as FastAPI with the same external contract. Verify the actual image and pin compatible versions. The brief flags a torchao/PEFT compatibility issue. Include package downloads, binary preparation, model loading, and warmup in the clean-start budget.

Start with one long-lived Python worker pinned to each T4. Each loads one frozen fp16 base replica and owns its jobs’ model state. Go owns the public job lifecycle. The worker forms physical batches within its assigned jobs and reports progress after completed logical optimizer steps. Define a small local protocol, for example framed messages over stdin/stdout with logs on stderr. Send each job’s payload once. Keep tensors, gradients, and optimizer state inside the worker. Write completed adapters to private, server-generated paths. Publish atomically and expose `done` only after the archive is ready to download. Shut down child workers with the service.

In the initial design, show the path from POST through assignment, tokenization, shared forward/backward, individual optimizer updates, export, and download. Identify who owns each state transition. Explain how a fast arrival gains service while batch jobs continue progressing, how active batches fit in GPU memory, and how a failed or retried micro-batch avoids a partial or duplicated optimizer step. Keep this a single-machine service.

## Public contract

Bind to `127.0.0.1:8000`. Implement the brief’s four endpoints with the exact field types and error behavior expected by the harness.

| Endpoint | Behavior |
|---|---|
| `POST /v1/jobs` | Accept `job_id`, `tier`, `lora`, `train`, and Alpaca `examples`. Return 200 with server-assigned `job_id`, fresh secret `token`, `tier`, and estimated `deadline` in Unix seconds. Invalid jobs return 400. Repeated client IDs are valid independent jobs. |
| `GET /v1/jobs/{id}` | Require the job’s bearer token. Return `status`, `done_steps`, `total_steps`, `loss`, and `done_at`. Status values are `queued`, `running`, `done`, and `failed`. |
| `GET /v1/jobs/{id}/adapter` | Check ownership first. Return 409 if unfinished. On success return a tar containing exactly two root files, `adapter_config.json` and `adapter_model.safetensors`. Verify loading with unmodified `PeftModel.from_pretrained`. |
| `GET /v1/stats` | Return 200 with JSON counters when ready to accept real training work. Both workers must be initialized by then. |

For both job-specific GET endpoints, missing, incorrect, or another job’s token must give the same 404 response as an unknown ID. Generate tokens with a cryptographically secure source. Keep tokens and user examples out of logs. Start within five minutes via `bash run.sh`. After readiness, the service makes no outbound network calls and reads no harness files. Prestage weights, tokenizer, and dependencies before readiness and configure offline model loading.

## Exact training and isolation requirements

- Freeze the original base. Use fp16 on T4. Train a fresh adapter from scratch per request, including repeated seeds and identical examples. Respect the requested rank (4–64), alpha (2 × rank in the scenarios), target projections, seed, constant learning rate, epochs, batch size, and max length. Support q/v only, all attention projections, and all linear projections.
- Use PEFT default initialization (A Kaiming-uniform, B zero) and LoRA dropout 0. Begin with fp32 trainable LoRA weights and optimizer state for numerical stability. Apply the correct alpha/r scaling. Give each job independent RNG, gradients, optimizer state, and step counters.
- Match the reference formatting in `soup-cli==0.78.0`, including `soup_cli.data.formats` and `build_assistant_only_labels`. Join instruction and optional input with a newline, apply Qwen’s chat template, and match the reference assistant labels under truncation and padding. Supervised tokens include the specified assistant header, empty think block, answer, and end marker. Check token IDs and labels on a fixture.
- Every job takes `ceil(n_examples / batch_size) × epochs` optimizer steps, including the remainder of **each** epoch. No early stopping. Each logical step minimizes that job’s mean answer-token loss across its examples. With gradient accumulation, divide the summed token losses by the total supervised-token count across the whole logical step. Match the reference for edge cases.
- Use AdamW with betas (0.9, 0.999), eps 1e-8, weight decay 0.01, constant requested LR, no warmup, and per-adapter gradient norm clipping at 1.0. No 8-bit optimizer states. A physical batch must preserve each job’s requested effective batch size. Inactive adapters must receive no update, including weight decay.
- Implement genuine mixed-adapter training. A simple first design uses separate padded rows for separate examples, batches the frozen base projection across rows, and applies each job’s LoRA residual only to its own rows and requested modules. Sum independently normalized per-job losses for the shared backward pass and update each adapter when its logical step is complete. Verify gradient flow through the frozen layers to earlier LoRA modules. If later concatenating sequences, enforce example boundaries in attention, position IDs, and shifted labels. Instrument actual adapters per pass so shared execution is observable.

## Milestones and evidence

1. **Single-job reference.** Get one real job through the API to a loadable adapter. Test tokens, duplicate IDs, tar structure, label masks, a partial final batch, step counts, and a PEFT reload. Use Go’s `testing`/`httptest` and Python `pytest` where they fit.
2. **Shared-step correctness.** Compare two independently trained adapters with the same two trained in a shared pass. On a small deterministic fixture, inspect losses, gradients, and one-step parameter updates using justified numerical tolerances. Exercise different ranks, target sets, answer lengths, and batch sizes. Change only one neighbor’s data. Verify that the other job’s update stays equivalent and the frozen base stays unchanged.
3. **Two-GPU scheduling.** Run real work on both workers. Begin with step-boundary scheduling and a memory budget. Use time since arrival, tier, job shape, and observed runtime for prioritization. Benchmark fast-job responsiveness and batch aging. The service may estimate deadlines from its own observations. Official baseline times and scoring inputs are unavailable to it at runtime.
4. **Measure performance.** Use the official harness, lightweight timers, CUDA events or PyTorch profiler, and peak GPU memory measurements as needed. Evaluate concrete hypotheses such as shared steps for Tiny jobs, length bucketing for Mixed, and step-boundary priority for Burst. Change one factor per comparison where feasible. Keep rejected ideas in the experiment record. Adopt added complexity only when measurements justify it.
5. **Package and verify.** Produce the runnable solution, notebook, and writeup draft. Run the open-seed harness on actual T4 ×2 when available. If this environment lacks the kit or GPUs, finish CPU-verifiable work, provide the executable Kaggle cells, and identify the exact remaining run. Record only observed measurements and distinguish local tests from official results.

## How the judges evaluate the service

| Scenario | Workload |
|---|---|
| Steady | 40 jobs arriving over time, roughly 30% fast |
| Burst | 50 batch jobs at time zero and 6 fast jobs across the first five minutes |
| Mixed | 30 jobs with heterogeneous ranks, targets, sequence lengths, effective batch sizes, and epochs |
| Tiny | 60 small jobs with batch sizes of 1–2 |

Fast deadlines are `max(60 seconds, 3 × that job’s baseline training time)` from arrival. Batch deadlines are six minutes from arrival. A completion includes polling `done` and successfully downloading the adapter. Deliver **every** adapter, even late ones. The scenario rate is on-time jobs divided by two GPUs times elapsed hours, i.e. `on_time_jobs / (2 × elapsed_hours)`. The score is the geometric mean of the four scenario rates relative to baseline. Startup is excluded. First tiebreak is lower mean fast-job p95 slowdown across scenarios when scores tie to two decimals. Next is earlier writeup submission.

A missing adapter, failed quality or isolation check, or violation of §1.1 can zero the entire submission. Each adapter is evaluated on 32 unseen examples. Mean validation loss increase versus baseline must be ≤0.01 in **each scenario**, and every single adapter’s increase must be ≤0.10. The secret-phrase test requires neighboring adapters to stay within 0.03 phrase-loss tolerance and the intended adapter to improve over the base by more than 1.0. In the random-neighbor test, the repeated job’s validation loss must change by at most 0.03. Hidden seeds and code review apply. Use one general service policy for normal jobs and checks. Keep validation data, scoring metadata, and harness-detection logic out of the service.

## Submission deliverables

- A Kaggle Notebook that runs without manual cell edits, uses GPU T4 ×2 with internet on and the official harness kit attached as input, and builds `/kaggle/working/solution` with `run.sh` inside. The judges copy that solution directory onto a clean machine. Test it independently of the notebook’s process state and preloaded imports.
- Embed the solution source in the notebook or clone it at a real pinned Git commit. Pin dependencies. Use actual discovered dataset paths or resolve them in notebook setup. Preserve official harness files.
- Run `bash run_stand.sh /kaggle/working/solution /kaggle/working/stand-out` from the appropriate kit directory on the open seed. Keep the results folder in the notebook output. Budget about 40 minutes per full run plus time for a clean rerun.
- Draft the competition writeup in my voice for review. Explain the architecture, shared training, isolation, scheduler, and measured trade-offs. Include links and licences for third-party code and the exact hypothesis table columns below. Mark unrun experiments as pending in the draft and fill them only from actual runs.

| # | Hypothesis | How it was tested | Result (number) | Conclusion |
|---|---|---|---|---|

Conclude with the implementation paths, commands actually run, observed results, and any remaining actions before I save the final notebook version and attach it to the competition writeup.
