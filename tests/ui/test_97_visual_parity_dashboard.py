# Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
"""Vizuálna parita Prehľadu s prototypom v1.2 — 1-obrazovkový NOC layout (issue #316/UI-21).

AK #316 (verbatim, viewport 1440×900):
  1. `document.documentElement.scrollHeight <= 1350` (dnes 2974 px; mockup 971 px).
  2. `statusband` začína pri `y <= 110 px`; všetkých 5 KPI kariet má výšku `<= 88 px`.
  3. `#funnel` je full-width (`width >= 1200 px`), výška `<= 72 px` (JEDEN
     horizontálny pás, nie multi-row `.card-grid`) a všetkých 5 `.stage`
     elementov leží na rovnakom `y` (± 8 px).
  4. `#daily-flow` je full-width (`width >= 1200 px`), obsahuje 10 `.barday`
     stĺpcov a stred dátumového popisku (`.d`) sedí pri každom dni v rámci
     ± 8 px od stredu stĺpcov (`.cols`) TOHO ISTÉHO dňa (žiadne prekrývanie/posun osi).

Selektory: `data-testid` tam, kde existuje (statusband, funnel, daily-flow,
KPI karty). `.stage`, `.barday`, `.cols`, `.d` sú VERBATIM triedy z issue textu —
issue ich predpisuje ako kontrakt markupu (rovnaká výnimka ako `.stage`
v test_72_funnel.py).

AC5 issue #316 (test_20/test_63/test_71/test_72/test_95 100 % zelené) sa
overuje spustením tých súborov; tento test meria LEN geometriu (AC1–AC4).
"""
import pytest

from conftest import BASE

VIEWPORT = {"width": 1440, "height": 900}

STATUSBAND = '[data-testid="statusband"]'
FUNNEL = '[data-testid="funnel"]'
DAILY_FLOW = '[data-testid="daily-flow"]'
KPI_CARD = "#kpi-strip .kpi-card"
BARD_DAY = ".barday"

# AC prahy (verbatim z issue #316)
MAX_SCROLL_HEIGHT = 1350
STATUSBAND_MAX_Y = 110
KPI_CARD_MAX_HEIGHT = 88
FUNNEL_MIN_WIDTH = 1200
FUNNEL_MAX_HEIGHT = 72
STAGE_Y_TOLERANCE = 8
FLOW_MIN_WIDTH = 1200
FLOW_DAYS = 10
DATE_CENTER_TOLERANCE = 8


async def _open_dashboard(page):
    """Prehľad @1440×900 (plný render, žiadny skeleton)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + "/")
    await page.wait_for_load_state("networkidle")
    await page.locator(STATUSBAND).first.wait_for()


async def _box(page, locator, name):
    box = await locator.bounding_box()
    assert box is not None, f"{name}: bounding_box() = None (element sa nevykreslil)"
    return box


async def test_dashboard_fits_one_screen(page, m7_seed):
    """AK 1: scrollHeight <= 1350 px (dnes 2974 px, mockup 971 px)."""
    await _open_dashboard(page)
    height = await page.evaluate("document.documentElement.scrollHeight")
    assert height <= MAX_SCROLL_HEIGHT, (
        f"Prehľad meria {height} px — AK #316 žiada <= {MAX_SCROLL_HEIGHT} px "
        f"(~1 obrazovka @1440×900; legacy T-7xx stena sa musí zložiť do <details>)"
    )


async def test_statusband_above_and_kpi_strip_compact(page, m7_seed):
    """AK 2: statusband začína y <= 110 px; 5 KPI kariet <= 88 px vysokých."""
    await _open_dashboard(page)

    sb = await _box(page, page.locator(STATUSBAND).first, "statusband")
    assert sb["y"] <= STATUSBAND_MAX_Y, (
        f"statusband začína na y={sb['y']:.0f} px — AK #316 žiada <= "
        f"{STATUSBAND_MAX_Y} px (h1 58 px patrí do .sr-only)"
    )

    cards = page.locator(KPI_CARD)
    n = await cards.count()
    assert n == 5, f"KPI rad má {n} kariet — AK #316 meria všetkých 5"
    heights = []
    for i in range(n):
        box = await _box(page, cards.nth(i), f"KPI karta {i}")
        heights.append(round(box["height"], 1))
    assert all(h <= KPI_CARD_MAX_HEIGHT for h in heights), (
        f"KPI karty majú výšky {heights} px — AK #316 žiada <= "
        f"{KPI_CARD_MAX_HEIGHT} px (mockup 76 px; dnes 108 px)"
    )


async def test_funnel_single_full_width_band(page, m7_seed):
    """AK 3: #funnel full-width (>= 1200 px), <= 72 px vysoký, 5 stage na jednom y."""
    await _open_dashboard(page)

    funnel = page.locator(FUNNEL).first
    box = await _box(page, funnel, "funnel")
    assert box["width"] >= FUNNEL_MIN_WIDTH, (
        f"#funnel je široký {box['width']:.0f} px — AK #316 žiada full-width "
        f">= {FUNNEL_MIN_WIDTH} px (nie stĺpec .dash-main)"
    )
    assert box["height"] <= FUNNEL_MAX_HEIGHT, (
        f"#funnel je vysoký {box['height']:.0f} px — AK #316 žiada <= "
        f"{FUNNEL_MAX_HEIGHT} px (jeden horizontálny pás, nie multi-row .card-grid)"
    )

    stages = page.locator(".stage")
    n = await stages.count()
    assert n == 5, f"funnel má {n} stage — AK #316 meria 5 fáz"
    ys = []
    for i in range(n):
        stage_box = await _box(page, stages.nth(i), f"stage {i}")
        ys.append(stage_box["y"])
    spread = max(ys) - min(ys)
    assert spread <= STAGE_Y_TOLERANCE, (
        f"stage y-pozície {[round(y, 1) for y in ys]} sa rozchádzajú o "
        f"{spread:.1f} px — AK #316 žiada rovnaké y (± {STAGE_Y_TOLERANCE} px)"
    )


async def test_daily_flow_bars_with_aligned_date_axis(page, m7_seed):
    """AK 4: #daily-flow full-width, 10 .barday, dátum vycentrovaný ± 8 px pod stĺpcami."""
    await _open_dashboard(page)

    flow = page.locator(DAILY_FLOW).first
    box = await _box(page, flow, "daily-flow")
    assert box["width"] >= FLOW_MIN_WIDTH, (
        f"#daily-flow je široký {box['width']:.0f} px — AK #316 žiada full-width "
        f">= {FLOW_MIN_WIDTH} px"
    )

    days = flow.locator(BARD_DAY)
    n = await days.count()
    assert n == FLOW_DAYS, (
        f"#daily-flow má {n} .barday stĺpcov — AK #316 žiada {FLOW_DAYS} dní "
        f"(zneužitý .sparkline s repeat(14,1fr) nechával 4 prázdne stĺpce)"
    )

    drift = []
    for i in range(n):
        day = days.nth(i)
        cols = await _box(page, day.locator(".cols"), f"deň {i} .cols")
        label = await _box(page, day.locator(".d"), f"deň {i} .d")
        cols_center = cols["x"] + cols["width"] / 2
        label_center = label["x"] + label["width"] / 2
        drift.append(abs(label_center - cols_center))
    worst = max(drift)
    assert worst <= DATE_CENTER_TOLERANCE, (
        f"dátumové popisky sú posunuté od stĺpcov o {[round(d, 1) for d in drift]} px "
        f"(max {worst:.1f}) — AK #316 žiada ± {DATE_CENTER_TOLERANCE} px "
        f"(dátum musí byť priamym potomkom .barday, nie samostatná os)"
    )
