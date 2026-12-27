#!/usr/bin/env python3
"""Mutation test for fieldcheck.py: single-token changes to the checked
lines of feMul, fold, sub and half, and deletions of single statements, must all be rejected.
Usage: mutants.py field.go [block...]   (run with the Python that has z3-solver)"""
import os
import re
import subprocess
import sys
import tempfile
from concurrent.futures import ThreadPoolExecutor

src = open(sys.argv[1]).read()
here = os.path.dirname(os.path.abspath(__file__))
swaps = [("a0", "a1"), ("a3", "a2"), ("b0", "b1"), ("b3", "b2"),
         ("t1", "t2"), ("t4", "t5"), ("h0", "h1"), ("l2", "l3"),
         (", c)", ", 0)"), (", 0)", ", c)"), ("feK", "0"), ("h3, 0, c", "h3, c, c")]
short = [("t[1]", "t[2]"), ("t[0]", "t[3]"), ("t1", "t2"), ("t0", "t3"),
         ("a.n", "b.n"), ("a.n[1]", "a.n[2]"), ("r.n[0]", "r.n[1]"), ("-c", "c"), (", c)", ", 0)"),
         (", 0)", ", 1)"), ("feK", "feP0"), ("Add", "Sub"), ("Sub", "Add"),
         ("-=", "+="), ("+=", "-="), ("!=", "=="), ("<<63", "<<62"),
         (">>1", ">>2"), ("odd", "0"), ("& 1", "& 2")]


def rejected(mut):
    with tempfile.NamedTemporaryFile("w", suffix=".go", delete=False) as f:
        f.write(mut)
    r = subprocess.run([sys.executable, "-I",
                        os.path.join(here, "fieldcheck.py"), f.name],
                       capture_output=True)
    os.unlink(f.name)
    return r.returncode != 0


# Mutants that do not change the program: c is still its zero initial value
# on the first row.
equivalent = {("t1, c = bits.Add64(l1, h0, 0)",
               "t1, c = bits.Add64(l1, h0, c)"),
              # The sum is even, so 1 more never carries, and the shift
              # drops it.
              ("t0, c = bits.Add64(a.n[0], odd&feP0, 0)",
               "t0, c = bits.Add64(a.n[0], odd&feP0, 1)")}

jobs = []
for name, swaps in (("feMul", swaps), ("fold", short), ("sub", short),
                    ("half", short)):
    if sys.argv[2:] and name not in sys.argv[2:]:
        continue
    m = re.search(r"// BEGIN CHECKED %s\n(.*?)// END CHECKED" % name, src, re.S)
    lo, hi = m.span(1)
    for lm in re.finditer(r"^[ \t]*[^/\s].*$", src[lo:hi], re.M):
        off, end = lo + lm.start(), lo + lm.end()
        line = src[off:end]
        if line.strip() == "}":
            continue
        for a, b in swaps:
            ml = line.replace(a, b, 1)
            if ml != line and (line.strip(), ml.strip()) not in equivalent:
                jobs.append(("%s: %s -> %s" % (name, line.strip(), ml.strip()),
                             src[:off] + ml + src[end:]))
        jobs.append(("%s: deletion of %s" % (name, line.strip()),
                     src[:off] + src[end + 1:]))

with ThreadPoolExecutor(os.cpu_count()) as pool:
    results = list(pool.map(lambda job: rejected(job[1]), jobs))
for (what, _), dead in zip(jobs, results):
    if not dead:
        print("SURVIVED:", what)
killed, survived = results.count(True), results.count(False)
print("killed %d, survived %d" % (killed, survived))
sys.exit(1 if survived else 0)
