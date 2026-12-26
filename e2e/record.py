#!/usr/bin/env python3
"""Runs a command in a terminal and writes what it shows, and when, as an asciicast. usage: record.py FILE COMMAND..."""
import codecs, fcntl, json, os, pty, struct, sys, termios, time

COLUMNS, ROWS = 104, 28
child, terminal = pty.fork()
if child == 0:
    os.environ["TERM"] = "xterm-256color"
    time.sleep(0.3)  # until the size is set
    os.execvp(sys.argv[2], sys.argv[2:])
fcntl.ioctl(terminal, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLUMNS, 0, 0))
decode = codecs.getincrementaldecoder("utf-8")("replace").decode
start = time.monotonic()
with open(sys.argv[1], "w") as out:
    print(json.dumps({"version": 2, "width": COLUMNS, "height": ROWS}), file=out)
    while True:
        try:
            data = os.read(terminal, 65536)
        except OSError:  # the terminal is closed
            break
        if not data:
            break
        text = decode(data)
        print(json.dumps([round(time.monotonic() - start, 3), "o", text]), file=out)
        sys.stdout.write(text)
        sys.stdout.flush()
sys.exit(os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]))
