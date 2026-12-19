"""Visual smoke: screenshoty kľúčových screnov v dark a light téme.

Snapshoty sa ukladajú do tmp/screenshots/ (gitignored) — slúžia na
manuálnu kontrolu a budúci visual-diff baseline. Nie je to pixel-diff
gate (to by bolo krehké), len smoke: screenshot existuje a je
neprázdny + základné kontrastné invarianty (bg farby témy sa aplikujú).
"""
import pathlib

from conftest import BASE, TMP

SCREENS = [
    ("dashboard", "/"),
    ("problems", "/problems"),
    ("config", "/config"),
    ("admin", "/admin"),
]

SHOT_DIR = TMP / "screenshots"


async def _theme(page, name):
    html = await page.locator("html").get_attribute("data-theme") or "dark"
    if html != name:
        await page.locator("details.user-menu summary").click()
        await page.locator("form.theme-toggle button.theme-btn").click()
        await page.wait_for_load_state("networkidle")
    assert (await page.locator("html").get_attribute("data-theme")) == name


async def test_screenshots_dark_and_light(page):
    SHOT_DIR.mkdir(parents=True, exist_ok=True)
    for theme in ("dark", "light"):
        await page.goto(BASE + "/")
        await _theme(page, theme)
        for name, path in SCREENS:
            await page.goto(BASE + path)
            await page.wait_for_load_state("networkidle")
            out = SHOT_DIR / f"{name}-{theme}.png"
            await page.screenshot(path=str(out), full_page=True)
            assert out.exists() and out.stat().st_size > 10000, \
                f"screenshot {out} prázdny/chýba"
    # invariant: dark bg ≠ light bg (html class/data-theme skutočne mení vzhľad)
    await page.goto(BASE + "/")
    await _theme(page, "dark")
    dark_bg = await page.evaluate(
        "getComputedStyle(document.body).backgroundColor")
    await _theme(page, "light")
    light_bg = await page.evaluate(
        "getComputedStyle(document.body).backgroundColor")
    assert dark_bg != light_bg, "téma nezmenila background (CSS tokeny nefungujú)"


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
