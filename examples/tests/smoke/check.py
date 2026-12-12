# Runs in /work/repo/tests/smoke. Anything written to $WORKSHOP_OUT comes back.
import json, os, platform
result = {"python": platform.python_version(), "ok": 2 + 2 == 4}
print(result)
with open(os.path.join(os.environ["WORKSHOP_OUT"], "result.json"), "w") as f:
    json.dump(result, f)
raise SystemExit(0 if result["ok"] else 1)
