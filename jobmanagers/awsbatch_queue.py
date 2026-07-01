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

# Batch states that mean the job has reached a terminal outcome. A job is
# reported DEAD only when describe-jobs explicitly returns one of these; every
# other case -- an active state, an unrecognized/empty status, or a job id that
# is absent from the response (wrong region/profile, eventual consistency, or a
# transient empty reply) -- is reported ALIVE. This keeps a misconfigured or
# flaky check from mass-declaring healthy jobs dead, while a genuine hard death
# (node loss, OOM, spot reclaim) is still caught: Batch reports those as FAILED.
TERMINAL = {"SUCCEEDED", "FAILED"}

# describe-jobs accepts at most 100 ids per call.
CHUNK = 100

# Hard cap (seconds) on a single describe-jobs call, so a wedged `aws` (stuck
# TLS/IMDS/network) can't block the queue check -- and thus suspend hard-death
# detection for the whole run -- indefinitely.
TIMEOUT = 60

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
        try:
            out, err = proc.communicate(timeout=TIMEOUT)
        except subprocess.TimeoutExpired:
            proc.kill()
            try:
                proc.communicate(timeout=5)
            except subprocess.TimeoutExpired:
                pass  # a surviving grandchild holds the pipe; stop waiting on it
            # A hung `aws` is transient -- back off and retry.
            err = b"describe-jobs timed out"
        else:
            if proc.returncode == 0:
                if not isinstance(out, str):
                    out = out.decode("utf-8", "replace")
                try:
                    data = json.loads(out)
                except ValueError:
                    # rc=0 but stdout wasn't valid JSON -- retry like a transient.
                    err = out.encode("utf-8", "replace")
                else:
                    jobs = data.get("jobs") if isinstance(data, dict) else None
                    if isinstance(jobs, list):
                        return jobs
                    # rc=0 but an unexpected JSON shape (null/list/number, or a
                    # non-list "jobs") -- retry like a transient rather than
                    # crashing past the malformed-output guard.
                    err = out.encode("utf-8", "replace")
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
        chunk = ids[start:start + CHUNK]
        status_by_id = {}
        for job in describe(chunk):
            if not isinstance(job, dict):
                continue  # skip a malformed element -> that id reads as alive
            jobid = job.get("jobId")
            if jobid:
                status_by_id[jobid] = job.get("status")
        # Reconcile requested vs returned: echo every id that is NOT known to be
        # terminal. Active, unknown-status, and absent ids are all reported alive
        # (conservative -- see TERMINAL), so a partial/empty describe-jobs reply
        # can never silently fail a still-running stage.
        for jobid in chunk:
            if status_by_id.get(jobid) not in TERMINAL:
                sys.stdout.write("%s\n" % jobid)
    return 0


if __name__ == "__main__":
    sys.exit(main())
