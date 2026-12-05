#!/usr/bin/env bash
# Starts the multi-LoRA service on 127.0.0.1:8000 (brief §1.1). Everything that needs the network
# happens here, before readiness; the workers then load the model offline.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PY="${MULTILORA_PYTHON:-python}"
MODEL_ID="Qwen/Qwen3-0.6B"

# Same pin as the harness. Kaggle's torchao 0.10 stops PEFT from building LoRA layers (brief §2).
"$PY" -m pip install -q 'soup-cli[train]==0.78.0'
"$PY" -m pip uninstall -y -q torchao

MODEL_DIR="$("$PY" -c "from huggingface_hub import snapshot_download; print(snapshot_download('$MODEL_ID'))")"

export HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 HF_DATASETS_OFFLINE=1
export PYTORCH_CUDA_ALLOC_CONF=expandable_segments:True
export MULTILORA_MODEL="$MODEL_DIR"
# Adapter archives live outside /kaggle/working, which the harness fills with its own results.
ARTIFACTS="${MULTILORA_ARTIFACT_ROOT:-/tmp/multilora-$$}"

exec "$HERE/multi-lora" -python "$PY" -worker-script "$HERE/worker/main.py" -artifact-root "$ARTIFACTS"
