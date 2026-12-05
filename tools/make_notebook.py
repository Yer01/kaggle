"""Builds submission.ipynb: embeds the solution sources, builds the Go binary, runs the official harness."""
import json
import sys
from pathlib import Path

repo = Path(sys.argv[1])
out = Path(sys.argv[2])
GO_VERSION = "1.23.4"
KIT_COMMIT = "7bcf04a76b0e400e6949dd28831f696a617ac65e"  # repo commit holding the official kit files
GO_SHA256 ="6924efde5de86fe277676e929dc9917d466efa02fb934197bc2eba35d5680971"  # go.dev/dl JSON listing
files = ["solution/go.mod", "solution/cmd/server/api.go", "solution/cmd/server/main.go",
         "solution/cmd/server/workers.go", "solution/worker/main.py", "solution/run.sh"]


def code(src):
    return {"cell_type": "code", "execution_count": None, "metadata": {}, "outputs": [], "source": src}


def md(src):
    return {"cell_type": "markdown", "metadata": {}, "source": src}


lines = ["# Writes the solution sources into /kaggle/working/solution (same files as the repo).\n",
         "from pathlib import Path\n", "DEST = Path('/kaggle/working')\n", "FILES = {}\n"]
for rel in files:
    text = (repo / rel).read_text(encoding="utf-8").replace("\r\n", "\n")
    lines.append(f"FILES[{json.dumps(rel)}] = {json.dumps(text)}\n")
lines += ["for rel, text in FILES.items():\n",
          "    path = DEST / rel\n",
          "    path.parent.mkdir(parents=True, exist_ok=True)\n",
          "    path.write_text(text, encoding='utf-8')\n",
          "    print('wrote', path, len(text), 'chars')\n"]

cells = [
    md("# Multi-LoRA backend: build the solution and run the official harness\n\n"
       "Accelerator **GPU T4 x2**, internet on, harness kit attached as input. The solution is a Go HTTP service "
       "(jobs, tokens, queueing) with one Python training worker per GPU that keeps Qwen3-0.6B resident and trains "
       "each job's PEFT LoRA adapter."),
    code("%%bash\nset -euo pipefail\npip install -q 'soup-cli[train]==0.78.0'\npip uninstall -y -q torchao\n"
         "python -c \"import torch, transformers, peft; print('torch', torch.__version__, 'transformers', "
         "transformers.__version__, 'peft', peft.__version__, 'gpus', torch.cuda.device_count())\"\n"
         "nvidia-smi --query-gpu=name,memory.total,driver_version --format=csv\n"),
    code("".join(lines)),
    code("%%bash\nset -euo pipefail\ncd /tmp\n"
         f"curl -sSLo go.tgz https://go.dev/dl/go{GO_VERSION}.linux-amd64.tar.gz\n"
         f"echo \"{GO_SHA256}  go.tgz\" | sha256sum -c -\n"
         "tar -xzf go.tgz\n"
         "cd /kaggle/working/solution\n"
         "GOTOOLCHAIN=local CGO_ENABLED=0 /tmp/go/bin/go build -o multi-lora ./cmd/server\n"
         "chmod +x run.sh multi-lora\nls -la /kaggle/working/solution\n"),
    md("Locate the harness kit: the attached input if present, otherwise the identical official files committed "
       "to the solution repository at a pinned commit."),
    code("%%bash\nset -euo pipefail\n"
         "FOUND=\"$(find /kaggle/input -name run_stand.sh -print -quit 2>/dev/null || true)\"\n"
         "if [ -n \"$FOUND\" ]; then\n"
         "  KIT=\"$(dirname \"$FOUND\")\"\n"
         "else\n"
         f"  curl -sSL https://codeload.github.com/Yer01/kaggle/tar.gz/{KIT_COMMIT} | tar -xz -C /tmp\n"
         f"  KIT=/tmp/kaggle-{KIT_COMMIT}/soup-backend-multi-lora\n"
         "fi\n"
         "echo \"$KIT\" > /kaggle/working/kit_path.txt\n"
         "echo \"harness kit: $KIT\"; ls \"$KIT\"\n"),
    md("Smoke test with the kit's quick check (dummy baseline, 14 small jobs): API gate, training and PEFT "
       "loading. Scores from it mean nothing."),
    code("%%bash\nset -uo pipefail\n"
         "KIT=\"$(cat /kaggle/working/kit_path.txt)\"\n"
         "mkdir -p /kaggle/working/smoke && cd /kaggle/working/smoke\n"
         "python \"$KIT/fake_ref.py\" Qwen/Qwen3-0.6B ref-quick.json\n"
         "setsid bash -c 'cd /kaggle/working/solution && exec bash run.sh' > solution.log 2>&1 &\n"
         "SVC=$!\n"
         "t0=$(date +%s)\n"
         "until curl -sf http://127.0.0.1:8000/v1/stats > /dev/null; do\n"
         "  sleep 2\n"
         "  if [ $(( $(date +%s) - t0 )) -gt 300 ] || ! kill -0 \"$SVC\" 2>/dev/null; then echo 'NOT READY'; tail -n 40 solution.log; exit 1; fi\n"
         "done\n"
         "echo \"ready after $(( $(date +%s) - t0 )) s\"\n"
         "python \"$KIT/stand_drive.py\" --reference ref-quick.json --out quick --quick\n"
         "python \"$KIT/stand_quality.py\" --drive quick --reference ref-quick.json --quick\n"
         "kill -TERM -- -\"$SVC\"; sleep 5; kill -KILL -- -\"$SVC\" 2>/dev/null\n"
         "while curl -sf http://127.0.0.1:8000/v1/stats > /dev/null; do sleep 1; done\n"
         "echo '== smoke solution.log (tail)'; tail -n 30 solution.log\n"),
    md("Full official run on the open seed (about 40 minutes)."),
    code("%%bash\nset -uo pipefail\n"
         "KIT=\"$(cat /kaggle/working/kit_path.txt)\"\n"
         "echo \"harness kit: $KIT\"\n"
         "cd \"$KIT\"\n"
         "bash run_stand.sh /kaggle/working/solution /kaggle/working/stand-out\n"),
    code("%%bash\necho '== score.md'; cat /kaggle/working/stand-out/score.md || true\n"
         "echo '== ready'; cat /kaggle/working/stand-out/ready.txt || true\n"
         "echo '== solution.log (tail)'; tail -n 60 /kaggle/working/stand-out/solution.log || true\n"),
]
nb = {"cells": cells, "metadata": {"kernelspec": {"display_name": "Python 3", "language": "python", "name": "python3"},
                                   "language_info": {"name": "python"}},
      "nbformat": 4, "nbformat_minor": 5}
out.write_text(json.dumps(nb, indent=1), encoding="utf-8")
print("wrote", out, out.stat().st_size, "bytes")
