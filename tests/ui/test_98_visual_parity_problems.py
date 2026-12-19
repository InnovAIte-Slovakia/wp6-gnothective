"""Vizuálna parita Problémov s prototypom v1.2 — kompaktný toolbar (issue #317/UI-22).

Referencia parity je ZAMRZNUTÝ artefakt `docs/ux/prototyp-v1.2.html` (sekcia
`#v-problemy`, riadky 431-459) — test nekontroluje pixel-diff, ale geometrické
a štrukturálne invarianty, ktoré sa dajú mechanicky prečítať z layoutu
a computed style @1440×900:

AK #317 (verbatim, viewport 1440×900):
  1. Pri predvolenom načítaní `/problems` je `[data-testid="problem-filters-drawer"]`
     zbalený (`open` nie je nastavený) a tabuľka `[data-testid="problems-table"]`
     začína pri `y <= 165 px` (dnes 421 px — 357 px stratených nad tabuľkou).
  2. Pri načítaní `/problems?flow=svc.*` sa drawer automaticky otvorí (`open`).
  3. Band chip (`chip-band-P1`) a time chip (`chip-time-7d`) majú rovnakú
     vertikálnu pozíciu `y` (± 8 px, jeden toolbar riadok) a `borderRadius <= 4 px`.
  4. `test_30`, `test_64`, `test_65`, `test_66`, `test_62`, `test_95` sú 100 %
     zelené — overuje sa spustením tých súborov (tento test meria LEN geometriu).

Nad rámec AK1-3 test stráži aj dva štrukturálne defekty, ktoré issue #317
menovite pomenúva (body „Zistené defekty" body 3 a 4): tabuľka musí byť v
`.panel` ráme (nie priamo na `--bg`) a riadok nesmie mať samostatný stĺpec
`detail` (celý riadok je klikateľný, detail odkaz sa zlieva do poslednej
bunky); side-panel musí mať `.panel-h` hlavičku a `.inline-verdict` box.

Selektory: `data-testid` tam, kde existuje (problem-filters-drawer,
problems-table, problem-row, problems-head, problems-shown-total, chip-band-P1,
chip-time-7d, problem-filters-drawer). `.panel`, `.panel-h`, `.inline-verdict`
sú VERBATIM triedy z issue textu (kontrakt markupu, rovnaká výnimka ako
`.stage` v test_97).
"""
import pytest

from conftest import BASE

VIEWPORT = {"width": 1440, "height": 900}

DRAWER = '[data-testid="problem-filters-drawer"]'
TABLE = '[data-testid="problems-table"]'
TABLE_HEAD = '[data-testid="problems-head"]'
ROW = '[data-testid="problem-row"]'
SUMMARY = '[data-testid="problems-shown-total"]'
CHIP_BAND = '[data-testid="chip-band-P1"]'
CHIP_TIME = '[data-testid="chip-time-7d"]'
CHIP_TIME_ALL = '[data-testid="chip-time-all"]'
LAYOUT = '[data-testid="problems-layout"]'
PANEL = '[data-testid="detail-panel"]'

# AC prahy (verbatim z issue #317)
TABLE_MAX_Y = 165
CHIP_Y_TOLERANCE = 8
CHIP_MAX_RADIUS = 4
# „šírka otvoreného panela 460px (zhodné s .wrap-split)" — issue #317 krok 4.
PANEL_WIDTH = 460
PANEL_WIDTH_TOLERANCE = 2


async def _open(page, path="/problems"):
    """Problémy @1440×900 (plný server render, žiadny skeleton)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + path)
    await page.wait_for_load_state("networkidle")


async def _box(page, locator, name):
    box = await locator.bounding_box()
    assert box is not None, f"{name}: bounding_box() = None (element sa nevykreslil)"
    return box


async def _radius(page, selector):
    """Computed border-radius v px (getComputedStyle vracia '3px')."""
    value = await page.evaluate(
        "(sel) => getComputedStyle(document.querySelector(sel)).borderTopLeftRadius",
        selector,
    )
    assert value.endswith("px"), f"{selector}: borderRadius = {value!r}, očakávam px"
    return float(value[:-2])


async def test_drawer_collapsed_and_table_starts_under_toolbar(page, m7_seed):
    """AK 1: drawer zbalený pri default load-e + tabuľka začína y <= 165 px."""
    await _open(page)

    drawer = page.locator(DRAWER)
    assert await drawer.count() == 1, (
        "na obrazovke chýba [data-testid=\"problem-filters-drawer\"] — "
        "filter formulár nie je zbalený v <details> (issue #317 krok 2)"
    )
    assert await drawer.get_attribute("open") is None, (
        "drawer filtrov je predvolene OTVORENÝ — pri neaktívnom pokročilom "
        "filtri musí byť zbalený (issue #317 krok 2)"
    )

    box = await _box(page, page.locator(TABLE).first, "problems-table")
    assert box["y"] <= TABLE_MAX_Y, (
        f"tabuľka začína na y={box['y']:.0f} px — AK #317 žiada <= "
        f"{TABLE_MAX_Y} px (dnes 421 px: h1 42 px + dvojriadkový formulár "
        f"131 px + dva rady piluliek + riadok počítadla)"
    )


async def test_drawer_auto_opens_with_flow_filter(page, m7_seed):
    """AK 2: `/problems?flow=svc.*` ⇒ drawer má `open` (aktívny filter)."""
    await _open(page, "/problems?flow=svc.*")

    drawer = page.locator(DRAWER)
    assert await drawer.count() == 1, (
        "na obrazovke chýba [data-testid=\"problem-filters-drawer\"] — "
        "filter formulár nie je zbalený v <details> (issue #317 krok 2)"
    )
    assert await drawer.get_attribute("open") is not None, (
        "drawer filtrov sa neotvoril pri aktívnom flow filtri (?flow=svc.*) — "
        "aktívny pokročilý filter musí byť viditeľný bez kliku (issue #317 krok 2)"
    )


async def test_band_and_time_chips_single_row_and_squared(page, m7_seed):
    """AK 3: band + time chip na jednom y (± 8 px) a borderRadius <= 4 px."""
    await _open(page)

    band = await _box(page, page.locator(CHIP_BAND), "chip-band-P1")
    time = await _box(page, page.locator(CHIP_TIME), "chip-time-7d")

    spread = abs(band["y"] - time["y"])
    assert spread <= CHIP_Y_TOLERANCE, (
        f"band chip y={band['y']:.0f} px a time chip y={time['y']:.0f} px sa "
        f"rozchádzajú o {spread:.1f} px — AK #317 žiada JEDEN toolbar riadok "
        f"(± {CHIP_Y_TOLERANCE} px), dnes dva oddelené rady piluliek"
    )

    for selector in (CHIP_BAND, CHIP_TIME):
        radius = await _radius(page, selector)
        assert radius <= CHIP_MAX_RADIUS, (
            f"{selector}: borderRadius = {radius}px — prototyp v1.2 má hranatý "
            f"3 px tag, AK #317 žiada <= {CHIP_MAX_RADIUS} px"
        )


async def test_summary_on_chip_row_right_aligned(page, m7_seed):
    """Issue #317 krok 1: „showing X of N" je V PRAVO na riadku chipov."""
    await _open(page)

    summary = await _box(page, page.locator(SUMMARY), "problems-shown-total")
    band = await _box(page, page.locator(CHIP_BAND), "chip-band-P1")
    time_all = await _box(page, page.locator(CHIP_TIME_ALL), "chip-time-all")

    spread = abs(summary["y"] - band["y"])
    assert spread <= CHIP_Y_TOLERANCE, (
        f"počítadlo riadkov y={summary['y']:.0f} px nie je na riadku chipov "
        f"(chip y={band['y']:.0f} px, rozdiel {spread:.1f} px) — prototyp v1.2 "
        f"má počítadlo vpravo v TOM ISTOM .chips riadku"
    )

    time_right = time_all["x"] + time_all["width"]
    assert summary["x"] >= time_right, (
        f"počítadlo začína na x={summary['x']:.0f} px, posledný time chip končí "
        f"na x={time_right:.0f} px — počítadlo patrí vpravo (margin-left:auto)"
    )


async def test_table_in_panel_frame_and_no_orphan_detail_column(page, m7_seed):
    """Defekt 3: tabuľka v `.panel` ráme, žiadny samostatný stĺpec `detail`."""
    await _open(page)

    framed = await page.evaluate(
        "(sel) => { const t = document.querySelector(sel); return !!(t && t.closest('.panel')); }",
        TABLE,
    )
    assert framed, (
        "tabuľka problémov nie je v .panel ráme — pláva priamo na --bg "
        "(issue #317 krok 3)"
    )

    # Redundantný stĺpec `detail`: bunka, ktorej CELÝ text je „detail", nesmie
    # existovať (odkaz sa zlieva do poslednej bunky, riadok je klikateľný).
    orphan = await page.evaluate(
        """(sel) => {
             const row = document.querySelector(sel + ' tbody tr');
             if (!row) return -1;
             return [...row.querySelectorAll('td')]
               .filter((td) => td.textContent.trim() === 'detail').length;
           }""",
        TABLE,
    )
    assert orphan == 0, (
        f"riadok má {orphan} samostatnú bunku „detail“ — celý riadok je "
        f"klikateľný, stĺpec je redundantný (issue #317 krok 3)"
    )

    head_cells = await page.locator(TABLE_HEAD).locator("th").count()
    row_cells = await page.locator(ROW).first.locator("td").count()
    assert head_cells == row_cells, (
        f"hlavička má {head_cells} stĺpcov, riadok {row_cells} buniek — "
        f"štrukturálna parita tabuľky sa rozišla"
    )


async def test_sidepanel_panel_header_verdict_box_and_width(page, m7_seed):
    """Defekt 4: side-panel má `.panel-h`, `.inline-verdict` box a 460 px šírku."""
    await _open(page)
    rows = page.locator(ROW)
    await rows.first.wait_for()
    await rows.first.click()

    panel = page.locator(PANEL)
    await panel.wait_for(state="visible")
    await page.wait_for_function(
        """(sel) => {
             const p = document.querySelector(sel);
             return !!p && p.getAttribute('hidden') === null && !!p.getAttribute('data-id');
           }""",
        arg=PANEL,
        timeout=5000,
    )

    head = panel.locator(".panel-h")
    assert await head.count() == 1, (
        "side-panel nemá .panel-h hlavičku (issue #317 krok 4: "
        "„Problem detail“ vľavo | „Esc = close“ + × vpravo)"
    )
    title = (await head.locator(".t").inner_text()).strip().lower()
    assert title == "problem detail", f".panel-h .t = {title!r}, want „Problem detail“"
    hint = (await head.locator(".r").inner_text()).strip().lower()
    assert "esc" in hint, f".panel-h .r = {hint!r}, want „Esc = close“"

    assert await panel.locator(".inline-verdict").count() >= 1, (
        "verdikt panelu nie je v ohraničenom .inline-verdict boxe "
        "(issue #317 krok 4)"
    )

    box = await _box(page, panel, "detail-panel")
    assert abs(box["width"] - PANEL_WIDTH) <= PANEL_WIDTH_TOLERANCE, (
        f"otvorený panel má šírku {box['width']:.0f} px — issue #317 žiada "
        f"{PANEL_WIDTH} px (zhodné s .wrap-split prototypu v1.2)"
    )
    layout = await _box(page, page.locator(LAYOUT), "problems-layout")
    assert box["x"] > layout["x"], "panel nie je vpravo od zoznamu"


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #317/UI-22: test_98 — vizuálna parita Problémov: AK1 drawer zbalený +
# tabuľka y <= 165 px, AK2 drawer auto-open pri ?flow=svc.*, AK3 band/time chip
# na jednom y (± 8 px) s borderRadius <= 4 px; naviac defekt 3 (tabuľka v .panel
# ráme, žiadna samostatná bunka „detail", parita hlava/riadok) a defekt 4
# (side-panel .panel-h „Problem detail" | „Esc = close", .inline-verdict box,
# 460 px šírka); 1440×900, selektory výlučne data-testid + triedy z issue textu)
