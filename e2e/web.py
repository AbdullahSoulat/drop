"""Browser and command line, end to end, against the real hub code on loopback.

Run in a Playwright container with the test hub and drop binaries in /b and a
writable /out for the screenshot."""
import os, subprocess as sp, time, hashlib, pathlib
from playwright.sync_api import sync_playwright, expect
W = pathlib.Path("/tmp/w"); W.mkdir(); OUT = pathlib.Path("/out")
URL = "http://127.0.0.1:8484"
def env(ip): return {**os.environ, "DROP_HUB": URL, "DROP_BIND": ip, "HOME": "/tmp"}
sp.Popen(["/b/testhub", "127.0.0.1:8484", str(W / "hub")])
time.sleep(1)
for n, ip in (("a", "127.0.0.2"), ("b", "127.0.0.3")): sp.Popen(["/b/drop", "agent", "-dir", str(W / n)], env=env(ip))
def drop(ip, *a): return sp.run(["/b/drop", *a], env=env(ip), capture_output=True, text=True, timeout=60)
def wait(p):
    for _ in range(200):
        if p.exists(): return p
        time.sleep(.1)
    raise SystemExit(f"{p} never arrived")
def h(p): return hashlib.sha256(pathlib.Path(p).read_bytes()).hexdigest()
big = W / "big file é.bin"; big.write_bytes(os.urandom(40 << 20))
with sync_playwright() as p:
    b = p.chromium.launch(); page = b.new_page(viewport={"width": 900, "height": 900}); errs = []
    page.on("pageerror", lambda e: errs.append(str(e))); page.on("console", lambda m: errs.append(m.text) if m.type == "error" else None)
    page.goto(URL)
    tile = page.locator(".tile", has_text="alpha"); expect(tile).to_contain_text("Online")
    with page.expect_file_chooser() as fc: tile.click()
    fc.value.set_files([str(big), __file__])
    expect(page.locator("#list")).to_contain_text("Delivered to alpha", timeout=30000)
    assert h(wait(W / "a" / big.name)) == h(big) and h(wait(W / "a" / "web.py")) == h(__file__); print("ok browser -> agent")
    page.fill("#text", "<b>hi</b> https://example.com"); page.click("#go")
    expect(page.locator(".t").first).to_contain_text("Delivered to alpha"); expect(page.locator(".t .name").first).to_have_text("<b>hi</b> https://example.com"); print("ok text, shown literally")
    r = drop("127.0.0.3", "text", "laptop", "https://example.com/x"); assert "Delivered" in r.stdout, r; print("ok cli text -> open page")
    cli = sp.Popen(["/b/drop", str(big), "lap"], env=env("127.0.0.2"), stdout=sp.PIPE, stderr=sp.DEVNULL, text=True)
    with page.expect_download() as d: page.locator(".dls a").first.click()
    assert h(d.value.path()) == h(big) and d.value.suggested_filename == big.name; assert "Delivered to laptop" in cli.communicate(timeout=30)[0]; print("ok cli -> browser download")
    (W / "dir").mkdir(); (W / "dir" / "x.txt").write_text("x")
    r = drop("127.0.0.2", str(W / "dir"), str(big), "beta"); assert "(directly)" in r.stdout, r; wait(W / "b" / "dir.zip"); assert h(wait(W / "b" / big.name)) == h(big); print("ok cli -> agent directly, with a folder")
    r = drop("127.0.0.2", str(big), "nobody"); assert r.returncode == 1 and "laptop" in r.stderr; print("ok unknown device:", r.stderr.strip())
    page.screenshot(path=str(OUT / "live.png")); assert not errs, errs
print("all ok")
