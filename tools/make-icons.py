#!/usr/bin/env python3
"""make-icons.py LOGO.svg: draws the three icons of the Windows app from our logo.

Only needed when the logo changes. Takes ImageMagick and Pillow, whose versions draw
a little differently, so the finished icons belong to the source.
"""
import io, struct, subprocess, sys
from pathlib import Path
from PIL import Image, ImageDraw

HERE = Path(__file__).resolve().parent.parent / "cmd/piccolo"
LOGO = sys.argv[1]
SLATE, PLASTER, GREY, AMBER = "#1c2830", "#e6e8e1", "#8b9298", "#e0a030"

png = subprocess.run(["convert", "-background", "none", "-density", "1200", str(LOGO), "-resize", "1024x1024", "png:-"], check=True, capture_output=True).stdout
mark = Image.open(io.BytesIO(png)).convert("RGBA").split()[3]
mark = mark.crop(mark.getbbox())


def tile(n, back, front, dot=None):
    N = n * 8
    im = Image.new("RGBA", (N, N))
    d = ImageDraw.Draw(im)
    d.rounded_rectangle((0, 0, N - 1, N - 1), radius=int(N * 0.22), fill=back)
    h = int(N * (0.60 if n > 32 else 0.68))
    w = mark.width * h // mark.height
    im.paste(Image.new("RGBA", (w, h), front), ((N - w) // 2 + N // 90, (N - h) // 2 + N // 40), mark.resize((w, h), Image.LANCZOS))
    if dot:
        r = int(N * 0.21)
        d.ellipse((N - 2 * r - N // 32 - 2, N - 2 * r - N // 32 - 2, N - 1, N - 1), fill=back)
        d.ellipse((N - 2 * r, N - 2 * r, N - N // 32, N - N // 32), fill=dot)
    return im.resize((n, n), Image.LANCZOS)


def image(im):
    """One picture of an icon: a bitmap when small, a PNG when big."""
    n = im.width
    if n > 64:
        b = io.BytesIO()
        im.save(b, "PNG", optimize=True)
        return b.getvalue()
    r, g, b, a = im.split()
    px = Image.merge("RGBA", (b, g, r, a)).transpose(Image.FLIP_TOP_BOTTOM).tobytes()
    mask = b"\0" * (((n + 31) // 32 * 4) * n)
    return struct.pack("<IiiHHIIiiII", 40, n, 2 * n, 1, 32, 0, len(px) + len(mask), 0, 0, 0, 0) + px + mask


SIZES = (16, 20, 24, 32, 40, 48, 64, 256)
ICONS = {
    1: [tile(n, SLATE, PLASTER) for n in SIZES],
    2: [tile(n, GREY, "#f2f3f0") for n in SIZES[:5]],  # the disk cannot be reached
    3: [tile(n, SLATE, PLASTER, AMBER) for n in SIZES[:5]],  # something is being sent
}


for id, pics in ICONS.items():
    head, data = struct.pack("<HHH", 0, 1, len(pics)), b""
    for im in pics:
        b, size = image(im), im.width % 256
        head += struct.pack("<BBBBHHII", size, size, 0, 0, 1, 32, len(b), 6 + 16 * len(pics) + len(data))
        data += b
    (HERE / f"icon{id}.ico").write_bytes(head + data)
