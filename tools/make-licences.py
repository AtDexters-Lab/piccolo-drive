#!/usr/bin/env python3
"""Collects the licences of everything by others in the Windows app, into cmd/piccolo/licences.txt.

They ask to come along with the program. The app puts them beside itself, and "About" opens them.
"""
import os, re, subprocess
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
RULE = "\n" + "-" * 78 + "\n\n"
texts = {}  # licence -> what it is for


def go(*args):
    env = {**os.environ, "GOOS": "windows", "GOARCH": "amd64", "CGO_ENABLED": "0"}
    return subprocess.run(["go", *args], cwd=HERE, env=env, check=True, capture_output=True, text=True).stdout.strip()


def add(name, folder):
    files = sorted(f for f in Path(folder).iterdir() if f.is_file() and re.match(r"(licen[cs]e|copying|notice)\b", f.name, re.I))
    assert files, f"{name} has no licence"
    texts.setdefault("\n".join(f.read_text().strip("\n") + "\n" for f in files), []).append(name)


add(f"Go {go('env', 'GOVERSION').removeprefix('go')}, https://go.dev", go("env", "GOROOT"))
for line in sorted(set(go("list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}", "./cmd/piccolo").split("\n"))):
    if line:
        path, version, folder = line.split(" ", 2)
        add(f"{path} {version}, https://pkg.go.dev/{path}@{version}", folder)

out = f"""Piccolo Drive for Windows is open source, under the GNU Affero General Public
License, version 3. Its source: https://github.com/AtDexters-Lab/piccolo-drive
That licence comes last here. Before it are those of the parts by others.
{RULE}WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos
https://github.com/winfsp/winfsp

Its own installer, version 2.2.26323, is in the app as it was released. The
source of that version: https://github.com/winfsp/winfsp/tree/v2.2

{(HERE / "cmd/piccolo/winfsp.txt").read_text().strip()}
"""
out += RULE + (HERE / "cmd/piccolo/ffmpeg.txt").read_text()
for text, names in texts.items():
    out += RULE + "\n".join(names) + "\n\n" + text
out += RULE + "Piccolo Drive\n\n" + (HERE / "LICENSE").read_text().strip("\n") + "\n"
(HERE / "cmd/piccolo/licences.txt").write_text(out)
print(f"licences of {3 + sum(map(len, texts.values()))} parts, {len(out)} bytes")
