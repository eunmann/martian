"""Split stage that FANS OUT one chunk per input value (concurrent Fargate
jobs), each writing its result to a FILE on EFS; the join reads those files
back. Exercises parallelism + inter-node file handoff over the shared FS."""

import json


def split(args):
    # One chunk per value -> N concurrent Batch jobs. mem_gb=2 -> valid Fargate.
    return {
        "chunks": [
            {"value": x, "__threads": 1, "__mem_gb": 2} for x in args.values
        ]
    }


def main(args, outs):
    # outs.square is an allocated file path on EFS; write the chunk's result.
    with open(outs.square, "w") as f:
        json.dump({"value": args.value, "square": args.value ** 2}, f)


def join(args, outs, chunk_defs, chunk_outs):
    total = 0.0
    for c in chunk_outs:
        with open(c.square) as f:  # read each chunk's file (written by its worker)
            total += json.load(f)["square"]
    with open(outs.result, "w") as f:
        json.dump({"sum": total, "n": len(chunk_outs)}, f)
