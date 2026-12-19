"""Správa — vizuálna parita #v-sprava s prototypom v1.2 (issue #320 / UI-25).

Vlna F5: obrazovka `/sprava` bola 6070 px jednoslúpcová stena kariet (6,7× viac
než mockup). Test stráži štrukturálne invarianty novej kompaktnej NOC podoby
oproti `docs/ux/prototyp-v1.2.html` (`#v-sprava`, riadky 576–604) — nie
pixel-diff, ale mechanicky čitateľné invarianty z DOM a computed style:

AK #320 (verbatim, viewport 1440×900):
  1. `[data-testid="sprava-subnav"]` existuje, je sticky, mono ≤ 12 px a nesie
     kotvové odkazy na VŠETKY vyrenderované sekcie (admin: #outbox ·
     #kalibracia · #kvalita · #config · #admin) — každý odkaz na existujúci
     element (RBAC-aware: link len na to, čo rola vidí).
  2. Pre admina sú `[data-testid="sprava-outbox"]` a
     `[data-testid="sprava-kalibracia"]` vedľa seba na rovnakom `y` (± 12 px),
     v 2-stĺpcovom gride (rovnaká šírka stĺpcov).
  3. `document.documentElement.scrollHeight <= 2400` (pokles z 6070 px o viac
     než 60 %).
  4. Legacy redirect kotvy `#outbox`, `#kalibracia`, `#kvalita`, `#config`,
     `#admin` existujú a každá sa dá otvoriť priamym fragmentom (server ich
     vyrenderuje; redirect reťazec `/admin` → `/sprava#admin` atď. stráži
     test_73_sprava.py, tu sa overuje, že cieľ naozaj existuje a je viditeľný).
  5. Ťažké bloky sú zbalené do `<details>`: JSON overlay editory (`rows="8"`
     namiesto 14, v `<details>` zatvorenom default) a Usage + Audit log
     (zbalené, `open` len keď ich používateľ otvorí). „New mute rule" je
     zbalený default a OTVORÍ SA pri prefill query (?service=…/?flow=…), aby
     starý workflow „Mute…" z problému fungoval bez kliku navyše.
  6. Outbox a Kalibrácia nenesú 36 px `.big-badge` stenu — čísla sú v
     kompaktnom `.kv` (≤ 14 px), čitateľné, s rovnakými `data-testid`.
  7. RBAC: viewer vidí v sub-nav len Calibration · Quality (kotvy #outbox,
     #config, #admin nie sú v DOM). Viewer fixture je env-gated rovnako ako
     v test_73_sprava.py (dev Keycloak nemá viewer používateľa v demo sade;
     keď chýba, test sa PRESKOČÍ s odkazom na Go TestSpravaSectionsRoleMatrix —
     žiadna predstieraná asercia).

Selektory: `data-testid`/id kontrakt markupu (rovnaká konvencia ako test_99/100).
"""
import os

import pytest

from conftest import BASE, HEADLESS

VIEWPORT = {"width": 1440, "height": 900}
SECTION_IDS = ("outbox", "kalibracia", "kvalita", "config", "admin")
SUDNAV_ADMIN = ["#outbox", "#kalibracia", "#kvalita", "#config", "#admin"]
SUDNAV_VIEWER = ["#kalibracia", "#kvalita"]
MAX_SCROLL_HEIGHT = 2400

NEW_MUTE_FOLD = "details:has(> summary:has(h2:has-text('New mute rule')))"


async def _open_sprava(page, path="/sprava"):
    """Prihlásená `/sprava` @1440×900 (bez fragmentu — meria sa celá stránka)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + path)
    await page.wait_for_load_state("networkidle")
    await page.get_by_test_id("sprava-kalibracia").wait_for()


async def test_subnav_sticky_mono_with_section_anchors(page):
    """AK1 — sticky `.sprava-subnav` s kotvami na všetky vyrenderované sekcie."""
    await _open_sprava(page)

    nav = page.get_by_test_id("sprava-subnav")
    await nav.wait_for()
    assert await nav.is_visible(), "sprava-subnav sa nevykreslil"

    style = await nav.evaluate(
        """el => {
             const cs = getComputedStyle(el);
             return {position: cs.position, fontFamily: cs.fontFamily,
                     fontSize: cs.fontSize};
           }""")
    assert style["position"] == "sticky", (
        f"sprava-subnav position = {style['position']!r}, issue #320 krok 1 "
        f"žiada sticky lištu (operátor nesmie stratiť navigáciu pri scrollovaní)")
    assert "mono" in style["fontFamily"].lower(), (
        f"sprava-subnav fontFamily = {style['fontFamily']!r} — prototyp má mono")
    size = float(style["fontSize"][:-2])
    assert size <= 12, f"sprava-subnav fontSize = {size}px, issue #320 žiada 11 px"

    hrefs = await nav.evaluate(
        "el => Array.from(el.querySelectorAll('a')).map(a => a.getAttribute('href'))")
    assert hrefs == SUDNAV_ADMIN, (
        f"sprava-subnav kotvy = {hrefs}, issue #320 krok 1 predpisuje "
        f"{SUDNAV_ADMIN} (poradie sekcií obrazovky)")

    # RBAC-aware kontrakt: odkazy == presne tie sekcie, ktoré sú vyrenderované.
    rendered = await page.evaluate(
        "ids => ids.filter(i => document.getElementById(i) !== null)",
        list(SECTION_IDS))
    assert [f"#{i}" for i in rendered] == hrefs, (
        f"sub-nav odkazuje na {hrefs}, ale vyrenderované sekcie sú "
        f"{['#' + i for i in rendered]} — link nesmie mieriť na chýbajúci element")
    missing = await page.evaluate(
        "hs => hs.filter(h => document.querySelector(h) === null)", hrefs)
    assert not missing, f"sub-nav kotvy bez cieľa v DOM: {missing}"

    # sticky aj naozaj drží pri scrolle (AK: in-page navigácia vždy poruke).
    await page.evaluate(
        "() => window.scrollTo(0, document.documentElement.scrollHeight)")
    await page.wait_for_timeout(100)
    box = await nav.bounding_box()
    assert box is not None and box["y"] <= 60, (
        f"po scrolle je sub-nav na y={box and box['y']} — sticky lišta sa "
        f"odlepila (topbar má 48 px, očakávame y ≤ 60)")


async def test_outbox_and_kalibracia_share_top_row(page):
    """AK2 — Outbox a Kalibrácia vedľa seba na rovnakom y (±12 px), 2 stĺpce."""
    await _open_sprava(page)

    out = page.get_by_test_id("sprava-outbox")
    cal = page.get_by_test_id("sprava-kalibracia")
    await out.wait_for()
    await cal.wait_for()

    ob = await out.bounding_box()
    cb = await cal.bounding_box()
    assert ob is not None and cb is not None, "bounding_box() = None (sekcia sa nevykreslila)"

    assert abs(ob["y"] - cb["y"]) <= 12, (
        f"outbox y={ob['y']}, kalibrácia y={cb['y']} — prototyp v1.2 ich má "
        f"VEDĽA SEBA (rovnaký y ± 12 px), nie pod sebou")
    assert cb["x"] >= ob["x"] + ob["width"] - 1, (
        f"kalibrácia x={cb['x']} nie je vpravo od outboxu "
        f"(x={ob['x']}, šírka={ob['width']}) — chýba 2-stĺpcový grid")
    assert abs(ob["width"] - cb["width"]) <= 2, (
        f"stĺpce nemajú rovnakú šírku: outbox {ob['width']} px vs "
        f"kalibrácia {cb['width']} px (grid-template-columns: repeat(2, minmax(0,1fr)))")

    cols = await page.locator(".sprava-top-grid").first.evaluate(
        "el => getComputedStyle(el).gridTemplateColumns")
    assert len(cols.split()) == 2, (
        f".sprava-top-grid gridTemplateColumns = {cols!r}, očakávame 2 stĺpce")


async def test_scroll_height_below_2400(page):
    """AK3 — scrollHeight ≤ 2400 px (z 6070 px, pokles o viac než 60 %)."""
    await _open_sprava(page)

    height = await page.evaluate("() => document.documentElement.scrollHeight")
    assert height <= MAX_SCROLL_HEIGHT, (
        f"scrollHeight = {height} px > {MAX_SCROLL_HEIGHT} px — issue #320 AK3 "
        f"(predtým 6070 px jednoslúpcová stena; cieľ ≤ 2400)")


@pytest.mark.parametrize("fragment", SECTION_IDS)
async def test_legacy_anchor_ids_exist_and_resolve(page, fragment):
    """AK4 — legacy kotvy #outbox…#admin sa otvoria priamym fragmentom."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + f"/sprava#{fragment}")
    await page.wait_for_load_state("networkidle")

    assert page.url.endswith(f"#{fragment}"), (
        f"URL po goto /sprava#{fragment} = {page.url!r}")

    el = page.locator(f"#{fragment}")
    assert await el.count() == 1, (
        f"kotva #{fragment} chýba v DOM — legacy redirect "
        f"(/admin → /sprava#admin a pod.) by pristál na prázdne miesto")
    assert await el.is_visible(), f"kotva #{fragment} existuje, ale nie je viditeľná"


async def test_heavy_blocks_folded(page):
    """AK5 — JSON editors rows=8 v `<details>`, Usage + Audit zbalené."""
    await _open_sprava(page)

    rows = await page.evaluate(
        """() => Array.from(document.querySelectorAll('#config-sections textarea'))
                   .map(t => t.getAttribute('rows'))""")
    assert rows, "#config-sections neobsahuje žiadny JSON editor textarea"
    assert all(r == "8" for r in rows), (
        f"JSON editery rows = {rows}, issue #320 krok 3 žiada rows=\"8\" "
        f"(predtým 14)")

    editors_folded = await page.evaluate(
        """() => {
             const ta = document.querySelector('#config-sections textarea');
             if (!ta) return null;
             const d = ta.closest('details');
             return d ? d.open : null;
           }""")
    assert editors_folded is False, (
        "JSON overlay editors nie sú v zatvorenom <details> — 3× 14-riadková "
        "stena textarea musí byť zbalená (issue #320 krok 3)")

    for testid in ("admin-usage-fold", "admin-audit-fold"):
        fold = page.get_by_test_id(testid)
        assert await fold.count() == 1, f"{testid} chýba (Usage/Audit nie sú zbalené)"
        assert await fold.evaluate("d => d.open") is False, (
            f"{testid} je otvorený — ťažké read-only tabuľky majú byť "
            f"zbalené do <details> (issue #320 krok 3)")

    # obsah zbalených blokov ostáva v DOM (funkčnosť sa nezachováva skrytím dát)
    assert await page.locator(
        "[data-testid='admin-usage-fold'] >> text=Tokens per day").count() == 1, (
        "Usage fold neobsahuje tabuľku Tokens per day")
    assert await page.locator(
        "[data-testid='admin-audit-fold'] >> text=Audit log").count() >= 1, (
        "Audit fold neobsahuje Audit log hlavičku")


async def test_new_mute_rule_fold_opens_on_prefill(page):
    """AK5 — New mute rule zbalený default, OTVORENÝ pri prefill query."""
    await _open_sprava(page)
    folded = await page.locator(NEW_MUTE_FOLD).first.evaluate("d => d.open")
    assert folded is False, (
        "New mute rule nie je zbalený default — formulár bez clicku zaberá "
        "celý blok (issue #320 krok 3)")

    await _open_sprava(page, "/sprava?service=api&flow=checkout")
    opened = await page.locator(NEW_MUTE_FOLD).first.evaluate("d => d.open")
    assert opened is True, (
        "New mute rule sa neotvoril pri prefill ?service=…&flow=… — workflow "
        "„Mute…“ z problému by stratil predvyplnenie z dohľadu")


async def test_outbox_kalibracia_compact_kv_not_big_badge(page):
    """AK6 — 36 px `.big-badge` stena je nahradená kompaktným `.kv`."""
    await _open_sprava(page)

    for testid in ("sprava-outbox", "sprava-kalibracia"):
        sec = page.get_by_test_id(testid)
        big = await sec.locator(".big-badge").count()
        assert big == 0, (
            f"{testid} stále nesie {big}× .big-badge (36 px číslo) — prototyp "
            f"v1.2 má kompaktné .kv riadky (pending / oldest / dead-letter …)")
        kv = await sec.locator(".kv").count()
        assert kv >= 1, f"{testid} nemá kompaktný .kv blok s číslami"

    size = await page.get_by_test_id("sprava-kalibracia").locator(
        ".kv dd").first.evaluate("el => parseFloat(getComputedStyle(el).fontSize)")
    assert size <= 14, f"kalibračné hodnoty majú {size} px — NOC kompakt žiada ≤ 14 px"

    # čísla ostávajú čitateľné cez pôvodné data-testid kontrakty
    for testid in ("kalibracia-confirmed", "kalibracia-downgraded",
                   "kalibracia-reinvestigated", "kalibracia-closed"):
        assert await page.get_by_test_id(testid).count() == 1, (
            f"{testid} po prechode na .kv zmizol (kontrakt sa nesmie stratiť)")


async def _login_as(pw, user, password):
    """Prihlási daného používateľa do GUI (vlastný browser, žiadny cache)."""
    browser = await pw.chromium.launch(headless=HEADLESS)
    ctx = await browser.new_context()
    page = await ctx.new_page()
    await page.goto(BASE + "/")
    await page.wait_for_selector("input[name=username]", timeout=20000)
    await page.fill("input[name=username]", user)
    await page.fill("input[name=password]", password)
    await page.click("#kc-login")
    await page.wait_for_load_state("networkidle")
    await page.wait_for_selector("details.user-menu", timeout=20000)
    return browser, ctx, page


async def test_subnav_is_rbac_aware_for_viewer(pw):
    """AK7 — viewer vidí v sub-nav len Calibration · Quality."""
    user = os.environ.get("GNOT_UI_VIEWER_USER", "")
    password = os.environ.get("GNOT_UI_VIEWER_PASS", "")
    if not user or not password:
        pytest.skip(
            "GNOT_UI_VIEWER_USER/GNOT_UI_VIEWER_PASS nie sú nastavené — dev KC "
            "nemá viewer používateľa v demo sade. RBAC render pokrýva Go "
            "TestSpravaSectionsRoleMatrix (gui_screens_s5_test.go) a admin vetvu "
            "sub-nav tu overuje test_subnav_sticky_mono_with_section_anchors "
            "(odkazy == vyrenderované sekcie). Žiadna predstieraná asercia.")

    browser, ctx, page = await _login_as(pw, user, password)
    try:
        await page.set_viewport_size(VIEWPORT)
        await page.goto(BASE + "/sprava")
        await page.get_by_test_id("sprava-kalibracia").wait_for()

        nav = page.get_by_test_id("sprava-subnav")
        await nav.wait_for()
        hrefs = await nav.evaluate(
            "el => Array.from(el.querySelectorAll('a')).map(a => a.getAttribute('href'))")
        assert hrefs == SUDNAV_VIEWER, (
            f"viewer sub-nav = {hrefs}, issue #320 krok 1: viewer vidí len "
            f"{SUDNAV_VIEWER}")
        missing = await page.evaluate(
            "hs => hs.filter(h => document.querySelector(h) === null)", hrefs)
        assert not missing, f"viewer sub-nav kotvy bez cieľa: {missing}"
    finally:
        await ctx.close()
        await browser.close()


# Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #320/UI-25: test_101 — geometrické AK vizuálnej parity Správy; sticky
# sub-nav s RBAC-aware kotvami, 2-stĺpcový vrch outbox+kalibrácia ±12 px,
# scrollHeight ≤ 2400 px (z 6070), legacy kotvy #outbox…#admin otvoriteľné
# fragmentom, zbalené <details> (JSON editors rows=8, Usage, Audit, New mute
# rule s prefill auto-open), kompaktné .kv namiesto .big-badge; 1440×900)
