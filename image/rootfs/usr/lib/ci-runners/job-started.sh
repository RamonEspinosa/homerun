#!/bin/bash
# The runner calls this when it has a job, before the job's first step. The agent
# then gets the job's cache disk from the host and starts Docker.
exec /usr/bin/python3 -I - <<'PY'
import json, os, socket, sys
with socket.socket(socket.AF_UNIX) as s:
    s.connect("/run/ci-runners/job.sock")
    with s.makefile("rw", encoding="utf-8") as stream:
        stream.write(json.dumps({"workflow": os.environ.get("GITHUB_WORKFLOW_REF"), "job": os.environ.get("GITHUB_JOB"),
                                 "workspace": os.environ.get("GITHUB_WORKSPACE")}) + "\n")
        stream.flush()
        answer = json.loads(stream.readline() or '{"ok": false, "text": "the VM\'s agent gave no answer"}')
print("Cache:", answer["text"])
sys.exit(0 if answer["ok"] else 1)
PY
