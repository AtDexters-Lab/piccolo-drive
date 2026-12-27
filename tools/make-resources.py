#!/usr/bin/env python3
"""Makes what Windows reads from the program: its icons, version and manifest.

There is no resource compiler here, so this writes the object file that the Go
linker takes in (cmd/piccolo/rsrc_windows_amd64.syso), from version.txt and the
three icons beside it. make-icons.py has drawn those.
"""
import struct
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent / "cmd/piccolo"
VERSION = tuple(map(int, (HERE / "version.txt").read_text().strip().split("."))) + (0,)


def pictures(icon):
    """The pictures in an icon file, each with its width."""
    b = icon.read_bytes()
    for i in range(struct.unpack_from("<H", b, 4)[0]):
        size, length, at = struct.unpack_from("<B7xII", b, 6 + 16 * i)
        yield size, b[at:at + length]


def align(b, n=4):
    return b + b"\0" * (-len(b) % n)


def block(key, value=b"", kids=(), text=False):
    head = key.encode("utf-16le") + b"\0\0"
    body = align(b"\0" * 6 + head) + value
    for k in kids:
        body = align(body) + k
    size = len(value) // 2 if text else len(value)
    return struct.pack("<HHH", len(body), size, 1 if text or not value else 0) + body[6:]


def version():
    a, b, c, d = VERSION
    fixed = struct.pack("<13I", 0xFEEF04BD, 0x10000, a << 16 | b, c << 16 | d, a << 16 | b, c << 16 | d, 0x3F, 0, 0x40004, 1, 0, 0, 0)
    text = {"CompanyName": "AtDexters Lab", "FileDescription": "Piccolo Drive", "ProductName": "Piccolo Drive", "OriginalFilename": "Piccolo Drive.exe",
            "FileVersion": f"{a}.{b}.{c}", "ProductVersion": f"{a}.{b}.{c}"}
    strings = [block(k, (v + "\0").encode("utf-16le"), text=True) for k, v in text.items()]
    return block("VS_VERSION_INFO", fixed, [block("StringFileInfo", kids=[block("040904b0", kids=strings)]),
                                            block("VarFileInfo", kids=[block("Translation", struct.pack("<HH", 0x409, 1200))])])


MANIFEST = f"""<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
<assemblyIdentity type="win32" name="Piccolo.Drive" version="{'.'.join(map(str, VERSION))}" processorArchitecture="amd64"/>
<dependency><dependentAssembly><assemblyIdentity type="win32" name="Microsoft.Windows.Common-Controls" version="6.0.0.0" processorArchitecture="*" publicKeyToken="6595b64144ccf1df" language="*"/></dependentAssembly></dependency>
<trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges><requestedExecutionLevel level="asInvoker" uiAccess="false"/></requestedPrivileges></security></trustInfo>
<compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application><supportedOS Id="{{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}}"/></application></compatibility>
<application xmlns="urn:schemas-microsoft-com:asm.v3"><windowsSettings><dpiAwareness xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">PerMonitorV2</dpiAwareness><longPathAware xmlns="http://schemas.microsoft.com/SMI/2016/WindowsSettings">true</longPathAware></windowsSettings></application>
</assembly>
""".encode()

# type -> id -> data
res = {3: {}, 14: {}, 16: {1: version()}, 24: {1: MANIFEST}}
n = 0
for id in 1, 2, 3:
    pics = list(pictures(HERE / f"icon{id}.ico"))
    group = struct.pack("<HHH", 0, 1, len(pics))
    for size, b in pics:
        n += 1
        res[3][n] = b
        group += struct.pack("<BBBBHHIH", size, size, 0, 0, 1, 32, len(b), n)
    res[14][id] = group


def directory(count):
    return struct.pack("<IIHHHH", 0, 0, 0, 0, 0, count)


leaves = [(t, i, d) for t in sorted(res) for i, d in sorted(res[t].items())]
at2 = 16 + 8 * len(res)
at3 = at2 + sum(16 + 8 * len(res[t]) for t in res)
at4 = at3 + 24 * len(leaves)
at5 = at4 + 16 * len(leaves)
one, two, three, four, five, fix = directory(len(res)), b"", b"", b"", b"", []
for t in sorted(res):
    one += struct.pack("<II", t, 1 << 31 | at2 + len(two))
    two += directory(len(res[t]))
    for i in sorted(res[t]):
        k = leaves.index((t, i, res[t][i]))
        two += struct.pack("<II", i, 1 << 31 | at3 + 24 * k)
for k, (t, i, d) in enumerate(leaves):
    three += directory(1) + struct.pack("<II", 0x409, at4 + 16 * k)
    fix.append(at4 + 16 * k)
    four += struct.pack("<IIII", at5 + len(five), len(d), 0, 0)
    five = align(five + d, 8)
raw = one + two + three + four + five
relocs = b"".join(struct.pack("<IIH", a, 0, 3) for a in fix)
start = 20 + 40
obj = struct.pack("<HHIIIHH", 0x8664, 1, 0, start + len(raw) + len(relocs), 1, 0, 0)
obj += struct.pack("<8sIIIIIIHHI", b".rsrc", 0, 0, len(raw), start, start + len(raw), 0, len(fix), 0, 0x40000040)
obj += raw + relocs + struct.pack("<8sIhHBB", b".rsrc", 0, 1, 0, 3, 0) + struct.pack("<I", 4)
(HERE / "rsrc_windows_amd64.syso").write_bytes(obj)
print(f"{len(leaves)} resources, {len(obj)} bytes")
