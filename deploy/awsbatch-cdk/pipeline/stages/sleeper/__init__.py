"""Sleeps long enough that we can terminate its Batch job mid-run (to simulate
a Spot reclaim / infra hard-death) and watch mrp detect + retry to recovery."""

import time


def main(args, outs):
    time.sleep(args.seconds)
    outs.done = True
