"""Image build gate (#42414): exits non-zero unless every package pinned in the given
requirements file is installed for this python3 at its pinned version and every module
it provides imports. Run as python3 -I -B check-python-packages.py <requirements file>."""

import importlib
import importlib.metadata as md
import re
import sys


def norm(name):
    return re.sub(r"[-_.]+", "-", name).lower()


with open(sys.argv[1]) as f:
    pins = {norm(n): v for n, v in re.findall(r"^([A-Za-z0-9_.-]+)==(\S+)", f.read(), re.M)}
installed = {norm(d.metadata["Name"]): d.version for d in md.distributions()}
bad = [f"{n}=={v} (installed: {installed.get(n)})" for n, v in sorted(pins.items()) if installed.get(n) != v]
provides = {}
for m, dists in md.packages_distributions().items():
    for d in dists:
        if norm(d) in pins and m.isidentifier():
            provides.setdefault(norm(d), set()).add(m)
bad += [f"{n} provides no importable module" for n in sorted(pins) if n in installed and not provides.get(n)]
modules = sorted(set().union(*provides.values()))
for m in modules:
    try:
        importlib.import_module(m)
    except Exception as e:  # noqa: BLE001 - any import failure fails the gate
        bad.append(f"import {m}: {e}")
if not pins or bad:
    sys.exit("python packages: " + "; ".join(bad or ["no pinned packages found"]))
print(f"python packages ok: {len(pins)} pinned, imported {', '.join(modules)}")
