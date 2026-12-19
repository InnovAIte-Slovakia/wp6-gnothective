"""Wall-display režim `/?wall=1` — akceptačné kritériá (issue #304 / UI-19).

Súbor je TDD RED dôkaz (slot test_74 rezervovaný pre wall — FCT-2026-1118-003):
asercie sú prvé, implementácia (wall.html + `.wall-mode` CSS + handler) v ďalšom
commite. Beží proti živému stacku (README „Jeden zelený env").

Pokrytie mechanického AK issue #304 (audit 2026-11-22 „Doplnenie zadania",
commit af16bc8) — verbatim:
  (1) `/?wall=1` KPI čísla majú computed `font-size >= 40px` (v oboch viewportoch
      1440×900 aj 1920×1080),
  (2) `scrollHeight <= innerHeight` (žiadny vertikálny scroll) v oboch viewportoch,
  (3) 0 mutačných formulárov (wall je čítací režim — search/actions/footer preč),
  (4) 0 console errors,
  (5) bez prebliknutia pozadia pri 15 s refreshi (tichý htmx swap celého
      `#wall-root`, žiadny full reload),
  (6) bez `?wall=1` sa štandardný PREHLAD nemení (`dash-overview`, žiadny
      `wall-root`, žiadna `.wall-mode` trieda).

Selektory sú výlučne `data-testid` (kontrakt markupu): `wall-root`, `wall-exit`
a existujúce KPI testidy z bloku `dashboardKPI` (PIT-2026-1121-004: KPI markup je
single source truth — wall nesmie mať druhý zdroj čísel).

Poznámka k refresh testu (15 s): čakanie na reálny htmx timer je pomalé, ale
overuje presne to, čo AK žiada — preto jeden test (1920×1080) čaká JEDEN refresh
cyklus (timeout 20 s), ostatné testy kontrolujú len refresh wiring v DOM. „Bez
prebliknutia" = (a) JS marker `window.__wallMarker` prežije swap (pri plnom
reloade by zmizol) a (b) vzorkovanie computed `background-color` tela počas
cyklu nevidí viac než jednu hodnotu.

Dynamické triedy/tokeny sa neasertujú — len štruktúra, rozmery a farba pozadia.
"""

import pytest

from conftest import BASE

WALL_URL = BASE + "/?wall=1"
DASHBOARD_URL = BASE + "/"

# KPI testidy z bloku "dashboardKPI" (partials.html) — rad #301.
KPI_TESTIDS = ("kpi-p1", "kpi-p2", "kpi-review", "kpi-running", "kpi-verdicts-dnes")

# AK: čísla čitateľné z 3–5 m ⇒ computed font-size aspoň 40 px.
MIN_KPI_FONT_PX = 40

# AK: žiadny vertikálny scroll pri týchto dvoch viewportoch.
VIEWPORTS = ((1440, 900), (1920, 1080))


def _console_errors(page):
    """Zbiera console errors + nezachytené page errory (AK: 0 console errors)."""
    errors = []
    page.on(
        "console",
        lambda msg: errors.append(msg.text) if msg.type == "error" else None,
    )
    page.on("pageerror", lambda exc: errors.append(str(exc)))
    return errors


async def _wall_root(page):
    """Vráti počet `wall-root` elementov po načítaní stránky (server-render)."""
    await page.wait_for_load_state("load")
    return await page.get_by_test_id("wall-root").count()


@pytest.mark.parametrize("width,height", VIEWPORTS)
async def test_wall_kpi_readable_no_scroll_no_forms_no_console_errors(
    page, width, height
):
    """AK (1)(2)(3)(4): KPI >= 40 px, žiadny scroll, 0 formulárov, 0 console errors."""
    await page.set_viewport_size({"width": width, "height": height})
    errors = _console_errors(page)

    await page.goto(WALL_URL)

    roots = await _wall_root(page)
    assert roots == 1, (
        f"/?wall=1 pri {width}×{height} nevykreslil práve jeden [data-testid="
        f"'wall-root'] (nájdené {roots}) — wall režim chýba (issue #304 AK: "
        "s parametrom je koreň wall-root, bez neho dash-overview)"
    )

    # (1) KPI čísla čitateľné z 3–5 m.
    for testid in KPI_TESTIDS:
        kpi = page.get_by_test_id(testid)
        assert await kpi.count() == 1, (
            f"wall nemá KPI kartu '{testid}' — KPI musí prísť z bloku "
            "dashboardKPI (single source, žiadna druhá kópia čísel)"
        )
        font_px = await kpi.evaluate(
            "el => parseFloat(getComputedStyle(el).fontSize)"
        )
        assert font_px >= MIN_KPI_FONT_PX, (
            f"wall KPI '{testid}' má computed font-size {font_px} px < "
            f"{MIN_KPI_FONT_PX} px (issue #304 AK: čitateľné z 3–5 m, "
            f"viewport {width}×{height})"
        )

    # (2) Žiadny vertikálny scroll pri danom viewporte.
    metrics = await page.evaluate(
        "() => ({scroll: document.documentElement.scrollHeight,"
        " inner: window.innerHeight})"
    )
    assert metrics["scroll"] <= metrics["inner"], (
        f"wall pri {width}×{height}: scrollHeight {metrics['scroll']} px > "
        f"innerHeight {metrics['inner']} px — AK žiada ZERO vertikálny scroll"
    )

    # (3) 0 mutačných formulárov.
    forms = await page.locator("form").count()
    assert forms == 0, (
        f"wall obsahuje {forms}× <form> — AK #304 žiada 0 mutačných formulárov "
        "(search/actions/footer sú vo wall režime skryté)"
    )

    # Exit link späť do štandardného prehľadu.
    exit_link = page.get_by_test_id("wall-exit")
    assert await exit_link.count() == 1, (
        "wall nemá exit link [data-testid='wall-exit'] — 'ukončiť wall-display' "
        "musí viesť späť na / (issue #304)"
    )
    assert await exit_link.get_attribute("href") == "/", (
        "wall exit link nemieri na '/'"
    )

    # Refresh wiring (silent refresh, bez meta refresh).
    refresh = page.locator('[hx-select="#wall-root"]')
    assert await refresh.count() >= 1, (
        "wall nemá refresh element s hx-select=\"#wall-root\" — tichý refresh "
        "celého wall rootu chýba"
    )
    assert await refresh.first.get_attribute("hx-get") == "/?wall=1", (
        "wall refresh nemá hx-get=\"/?wall=1\""
    )
    assert await refresh.first.get_attribute("hx-trigger") == "every 15s", (
        "wall refresh nemá hx-trigger=\"every 15s\""
    )
    assert await page.locator('meta[http-equiv="refresh"]').count() == 0, (
        "wall používa meta refresh — AK žiada tichý refresh bez prebliknutia"
    )

    # (4) 0 console errors (po ustálení stránky).
    await page.wait_for_timeout(1000)
    assert errors == [], f"wall vygeneroval console errors: {errors}"


async def test_wall_refresh_is_silent_without_background_flash(page):
    """AK (5): jeden 15 s refresh cyklus = tichý htmx swap bez prebliknutia.

    Vyhodnotenie: (a) marker `window.__wallMarker` nastavený pred refreshom
    prežije — plný reload by ho zahodil; (b) vzorkovanie computed
    `background-color` tela počas cyklu (50 ms) nesmie vidieť viac než jednu
    hodnotu. Jeden viewport (1920×1080) zámerne — layout pokrýva
    parametrizovaný test, tu ide o časovanie.
    """
    await page.set_viewport_size({"width": 1920, "height": 1080})
    errors = _console_errors(page)
    await page.goto(WALL_URL)

    roots = await _wall_root(page)
    assert roots == 1, (
        f"/?wall=1 nevykreslil [data-testid='wall-root'] (nájdené {roots}) — "
        "refresh cyklus nemá čo obnovovať (issue #304 AK)"
    )

    await page.evaluate(
        """() => {
            window.__wallMarker = "kept";
            window.__wallBgs = [];
            window.__wallSample = setInterval(() => {
                const bg = getComputedStyle(document.body).backgroundColor;
                const last = window.__wallBgs[window.__wallBgs.length - 1];
                if (last !== bg) window.__wallBgs.push(bg);
            }, 50);
        }"""
    )

    try:
        async with page.expect_response(
            lambda r: r.request.method == "GET" and "?wall=1" in r.url,
            timeout=20000,
        ) as resp_info:
            pass
        resp = await resp_info.value
    except Exception as exc:  # noqa: BLE001 — prekladáme na AssertionError s dôkazom
        raise AssertionError(
            "wall nespustil refresh GET /?wall=1 do 20 s (hx-trigger=\"every "
            f"15s\" chýba alebo nemá hx-get): {exc}"
        ) from exc

    assert resp.status == 200, (
        f"wall refresh GET /?wall=1 vrátil {resp.status}, očakávame 200"
    )

    # Nechaj swap dobehnúť a odstav vzorkovanie.
    await page.wait_for_timeout(500)
    marker = await page.evaluate("() => window.__wallMarker")
    assert marker == "kept", (
        "wall refresh urobil plný reload (JS marker neprežil) — AK žiada tichý "
        "htmx swap #wall-root, nie obnovu celej stránky"
    )
    backgrounds = await page.evaluate(
        "() => { clearInterval(window.__wallSample); return window.__wallBgs; }"
    )
    assert len(backgrounds) <= 1, (
        "počas wall refreshu sa zmenila farba pozadia tela "
        f"({backgrounds}) — AK žiada bez prebliknutia (žiadny flash tmavého pozadia)"
    )

    assert errors == [], f"wall refresh vygeneroval console errors: {errors}"


async def test_dashboard_without_param_unchanged(page):
    """AK (6): bez `?wall=1` sa štandardný PREHLAD nemení (žiadny regres)."""
    await page.set_viewport_size({"width": 1440, "height": 900})
    errors = _console_errors(page)
    await page.goto(DASHBOARD_URL)

    dash = page.get_by_test_id("dash-overview")
    await dash.first.wait_for(timeout=5000)
    assert await dash.count() == 1, (
        "bez ?wall=1 nemá prehľad presne jeden [data-testid='dash-overview']"
    )
    assert await page.get_by_test_id("wall-root").count() == 0, (
        "bez ?wall=1 sa vykreslil wall-root — štandardný prehľad sa nesmie meniť"
    )
    body_class = await page.evaluate("() => document.body.className")
    assert "wall-mode" not in body_class, (
        f"bez ?wall=1 má body triedu .wall-mode ({body_class!r}) — wall CSS "
        "nesmie zasiahnuť štandardný prehľad"
    )

    await page.wait_for_timeout(500)
    assert errors == [], f"štandardný prehľad vygeneroval console errors: {errors}"


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #304/UI-19 S1: TDD RED — test_74_wall.py: (1) KPI computed font-size >= 40 px,
#  (2) scrollHeight <= innerHeight, (3) 0 formulárov, (4) 0 console errors pri 1440×900
#  aj 1920×1080; (5) jeden 15 s refresh cyklus = tichý htmx swap #wall-root bez
#  prebliknutia pozadia (JS marker + vzorkovanie background-color); (6) bez parametra
#  dash-overview bez wall-root/.wall-mode. Slot test_74 rezervovaný (FCT-2026-1118-003).)
