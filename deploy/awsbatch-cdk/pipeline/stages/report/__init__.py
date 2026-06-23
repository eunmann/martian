"""Reads the upstream stage's FILE output and produces a string. Confirms a
file written by one stage's worker is readable by a downstream stage."""

import json


def main(args, outs):
    with open(args.result) as f:
        d = json.load(f)
    outs.summary = "sum of %d squares = %g" % (d["n"], d["sum"])
