#!/usr/bin/env python3
#
# Queries AWS Batch about a list of jobs and returns the ids of those that are
# still queued or running. Martian reads the job ids on stdin (one per line) and
# expects the still-alive ids back on stdout (one per line), exactly like
# slurm_queue.py / sge_queue.py.
#
# This script is identical for the Step 0 local/fake test and a real AWS run:
# only the `aws` binary on PATH differs (a stub vs. the real CLI). Both speak
# `aws batch describe-jobs --jobs ... --output json`.

import json
import subprocess
import sys
import time

# Batch states that mean the job has NOT finished yet.
ACTIVE = {"SUBMITTED", "PENDING", "RUNNABLE", "STARTING", "RUNNING"}

# describe-jobs accepts at most 100 ids per call.
CHUNK = 100

# Retry transient describe-jobs failures (throttling, network, malformed output)
# with bounded backoff; permanent errors are not retried. On give-up the script
# exits non-zero, which Martian treats as "all jobs still running".
MAX_TRIES = 4
BASE_DELAY = 1.0
TRANSIENT_HINTS = (
    "throttl", "rate exceeded", "toomanyrequests", "requestlimitexceeded",
    "serviceunavailable", "service unavailable", "internalfailure",
    "internal error", "timed out", "timeout", "connection", "could not connect",
    "temporarily", "503", "500",
)


def get_ids():
    ids = []
    for line in sys.stdin.readlines():
        jobid = line.strip()
        if jobid:
            ids.append(jobid)
    return ids


def _looks_transient(err):
    text = err.decode("utf-8", "replace") if isinstance(err, bytes) else str(err)
    text = text.lower()
    return any(hint in text for hint in TRANSIENT_HINTS)


def describe(ids):
    """Return the job objects for the given ids, retrying transient failures
    with bounded backoff and failing fast on permanent ones. Raises on give-up."""
    cmd = ["aws", "batch", "describe-jobs", "--jobs"] + ids + ["--output", "json"]
    err = b""
    for attempt in range(MAX_TRIES):
        proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        out, err = proc.communicate()
        if proc.returncode == 0:
            if not isinstance(out, str):
                out = out.decode("utf-8", "replace")
            try:
                return json.loads(out).get("jobs", [])
            except ValueError:
                # rc=0 but stdout wasn't valid JSON -- retry like a transient.
                err = out.encode("utf-8", "replace") if isinstance(out, str) else out
        elif not _looks_transient(err):
            break
        if attempt + 1 < MAX_TRIES:
            time.sleep(BASE_DELAY * (2 ** attempt))
    raise OSError(err)


def main():
    ids = get_ids()
    if not ids:
        return 0
    for start in range(0, len(ids), CHUNK):
        for job in describe(ids[start:start + CHUNK]):
            if job.get("status") in ACTIVE:
                jobid = job.get("jobId")
                if jobid:
                    sys.stdout.write("%s\n" % jobid)
    return 0


if __name__ == "__main__":
    sys.exit(main())
