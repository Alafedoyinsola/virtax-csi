#!/usr/bin/env python3
"""Puts asciicasts of the same size one after the other. usage: join.py OUT FIRST SECOND..."""
import json, sys

start, size = 0, None
with open(sys.argv[1], "w") as out:
    for name in sys.argv[2:]:
        with open(name) as cast:
            header = json.loads(next(cast))
            if size is None:
                size = (header["width"], header["height"])
                print(json.dumps(header), file=out)
            assert size == (header["width"], header["height"]), f"{name} has another size"
            at = 0
            for line in cast:
                at, kind, text = json.loads(line)
                print(json.dumps([round(start + at, 3), kind, text]), file=out)
            start += at
