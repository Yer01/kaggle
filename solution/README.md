# Local multi-LoRA API

The Go service listens on `127.0.0.1:8000`. It starts two Python processes and exposes their readiness, job progress, and finished archives over HTTP. This first milestone includes a synthetic worker in `tests/fixtures/` for exercising the service before a training worker and the official kit are available.

## Run locally

From `solution/`, with Go 1.22 or later and a working Python 3.10+ interpreter, run:

```sh
go run ./cmd/server -python python -worker-script ../tests/fixtures/protocol_worker.py -artifact-root ../.local/adapters
```

Use `-python` to select the interpreter. Supply a private, writable artifact directory using `-artifact-root`. The service creates a directory per job and keeps completed archives available for download for the life of the process. Job state and credentials are held in memory. Stop the foreground service with Ctrl+C. The fixture publishes synthetic archive members and must only be selected for local testing.

## HTTP contract for the local fixture

| Request | Expected result |
|---|---|
| `GET /v1/stats` | 503 until both workers are ready. Then 200 with queued, running, done, and failed counts. |
| `POST /v1/jobs` | 200 with a fresh server ID, bearer token, tier, and Unix deadline. Invalid jobs receive 400. |
| `GET /v1/jobs/{id}` | With the matching bearer token, returns status, completed and total steps, loss, and completion time. |
| `GET /v1/jobs/{id}/adapter` | With the matching bearer token, 409 until published, then 200 with the tar. Both job routes return the same 404 for unknown IDs and invalid ownership. |

The local request shape below is provisional until checked against the official generator. Clients should keep the returned token in memory and send it in the `Authorization: Bearer …` header.

```json
{
  "job_id": "example",
  "tier": "fast",
  "lora": {"r": 8, "alpha": 16, "target_modules": ["q_proj", "v_proj"]},
  "train": {"seed": 42, "lr": 0.001, "epochs": 2, "batch_size": 2, "max_length": 128},
  "examples": [{"instruction": "Say hello", "input": "", "output": "Hello"}]
}
```

## Worker interface

The server sets `CUDA_VISIBLE_DEVICES` separately for each child and provides the absolute artifact directory in `MULTILORA_ARTIFACT_ROOT`. Each pipe message is UTF-8 JSON preceded by a four-byte, big-endian length. The server bounds submissions at 32 MiB per frame and incoming events at 64 KiB. Stdout is reserved for events. The public service does not forward child stderr.

The worker sends `ready` after initialization. Go sends `submit` with `id`, `payload`, and `total_steps`. The worker returns `started`, then `progress` with absolute `done_steps` and numeric `loss`. After atomically publishing `<id>/adapter.tar`, it sends `published`. All job events include the server-issued `id`. The worker may send `failed`. A child exit fails its outstanding jobs and makes the service unavailable for new jobs. Existing owners can continue to poll and download finished jobs.

## Verification

Use repository-local temporary paths and caches for Go. For example, from the repository root in PowerShell:

```powershell
$scratch = (New-Item -ItemType Directory -Force .local/go-tmp).FullName
$env:GOTMPDIR = $scratch
$env:TMP = $scratch
$env:TEMP = $scratch
$env:GOCACHE = Join-Path $PWD '.local/go-cache'
$env:GOPATH = Join-Path $PWD '.local/go-path'
$env:GOENV = 'off'
$env:GOTELEMETRY = 'off'
$env:GOTOOLCHAIN = 'local'
$env:GOPROXY = 'off'
$env:MULTILORA_TEST_PYTHON = (Get-Command python -CommandType Application).Source
```

Point `MULTILORA_TEST_PYTHON` to a working interpreter if Windows resolves `python` to a Store alias. Run these checks from `solution/` with the approved toolchain:

```sh
go test -count=1 ./...
go test -count=1 -tags=integration ./...
go vet -tags=integration ./...
gofmt -l cmd/server
```

The integration test runs the HTTP service on a private loopback port, starts both Python fixtures, checks the completed download, and shuts the service down. From the repository root run `python -B -m unittest discover -s tests -p test_protocol_worker.py -v` to test the Python subprocess independently. The official client, real PEFT reload, GPU training, and competition score are separate milestones.
