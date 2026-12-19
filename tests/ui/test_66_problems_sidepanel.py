"""Side-panel detail problému (issue #294/UI-9, vlna F2).

Akceptačné kritériá issue #294 (P-2, fallback §7.3):
  (a) `j`, `j`, `Enter` otvorí panel s 3. riadkom zoznamu (data-id zhoda panel
      vs 3. `problem-row`) a filtre v URL zostanú nezmenené.
  (b) `Esc` zavrie panel (`hidden`) a tabuľka má plnú šírku (bounding box
      ≥ 95 % šírky kontajnera).
  (c) Priamy GET `/problems/{id}` bez HX vráti 200 celú stránku s otvoreným
      panelom (deep-link, žiadny fragment).

Selektory sú VÝHRADNE data-testid (`problem-row`, `detail-panel`,
`problems-layout`, `problems-table`) — identita elementu ide cez testid,
`data-id`/`hidden` sú len hodnoty, ktoré test číta.
"""

from conftest import BASE

PANEL = "detail-panel"
ROW = "problem-row"
LAYOUT = "problems-layout"
TABLE = "problems-table"

# Filtre v URL (kontrakt: panel nesmie stratiť kontext zoznamu — filtre zostávajú).
FILTERS = "?priority=P1&time=all&limit=50"


async def test_jk_moves_selection_and_loads_panel(page):
    """(a) j, j, Enter → panel ukazuje 3. riadok; filtre v URL sú nezmenené.

    Kurzor zoznamu je na prvom riadku (app.js), takže prvé `j` posunie výber na
    2. riadok a druhé na 3. riadok; `Enter` otvorí panel práve vybraného riadku.
    """
    await page.goto(BASE + "/problems" + FILTERS)
    rows = page.get_by_test_id(ROW)
    await rows.first.wait_for()
    n = await rows.count()
    assert n >= 3, f"seed potrebuje aspoň 3 riadky pre j/j/Enter, má {n}"

    want = await rows.nth(2).get_attribute("data-id")
    assert want, "3. problem-row nemá data-id (identita riadku chýba)"

    await page.keyboard.press("j")
    await page.keyboard.press("j")
    await page.keyboard.press("Enter")

    panel = page.get_by_test_id(PANEL)
    await panel.wait_for(state="visible")
    await page.wait_for_function(
        """([testid, id]) => {
          const p = document.querySelector('[data-testid="' + testid + '"]');
          return !!p && p.getAttribute('hidden') === null && p.getAttribute('data-id') === id;
        }""",
        arg=[PANEL, want],
        timeout=5000,
    )
    got = await panel.get_attribute("data-id")
    assert got == want, f"panel ukazuje riadok {got}, očakávame 3. riadok {want}"

    url = page.url
    for fragment in ("priority=P1", "time=all", "limit=50"):
        assert fragment in url, f"filter {fragment} zmizol z URL po j/k/Enter: {url}"


async def test_esc_closes_panel_and_table_full_width(page):
    """(b) Esc → panel `hidden`, tabuľka ≥ 95 % šírky kontajnera (plná šírka)."""
    await page.goto(BASE + "/problems" + FILTERS)
    rows = page.get_by_test_id(ROW)
    await rows.first.wait_for()

    await rows.first.click()  # klik na riadok otvorí panel (P-2)
    panel = page.get_by_test_id(PANEL)
    await panel.wait_for(state="visible")
    await page.wait_for_function(
        """(testid) => {
          const p = document.querySelector('[data-testid="' + testid + '"]');
          return !!p && p.getAttribute('hidden') === null && !!p.getAttribute('data-id');
        }""",
        arg=PANEL,
        timeout=5000,
    )

    await page.keyboard.press("Escape")
    await page.wait_for_function(
        """(testid) => {
          const p = document.querySelector('[data-testid="' + testid + '"]');
          return !!p && p.getAttribute('hidden') !== null;
        }""",
        arg=PANEL,
        timeout=5000,
    )
    assert await panel.get_attribute("hidden") is not None, "Esc nezavrel panel (chýba hidden)"

    layout_box = await page.get_by_test_id(LAYOUT).bounding_box()
    table_box = await page.get_by_test_id(TABLE).bounding_box()
    assert layout_box and table_box, "bounding box kontajnera/tabuľky chýba"
    ratio = table_box["width"] / layout_box["width"]
    assert ratio >= 0.95, (
        f"tabuľka nie je plná šírka po zatvorení panela: "
        f"{table_box['width']:.1f}/{layout_box['width']:.1f} = {ratio:.3f} (< 0.95)"
    )


async def test_row_menu_and_actions_do_not_open_panel(page):
    """(d) issue #340: klik na ⋯ summary / Investigate vnútri riadku panel NEotvorí.

    Pred #340 držal guard podmienkový hx-trigger riadku; htmx 2.0.11 takú
    podmienku kompiluje cez Function()/eval a pod platformovou CSP bez
    'unsafe-eval' ju zhodí (EvalError → eventFilter = null → trigger bez
    strážcu), takže na dev/prod klik na ⋯/Investigate otvoril AJ panel.
    Po #340 guard aplikuje delegácia v app.js — žiadny eval, správanie je
    nezávislé od CSP (preto je test zelený aj lokálne, kde CSP nie je).
    """
    await page.goto(BASE + "/problems" + FILTERS)
    rows = page.get_by_test_id(ROW)
    await rows.first.wait_for()
    panel = page.get_by_test_id(PANEL)
    await panel.wait_for(state="attached")
    assert await panel.get_attribute("hidden") is not None, (
        "panel má byť pri načítaní zatvorený (hidden)"
    )

    # ⋯ summary vnútri riadku — otvorí menu, NIE panel (guard: summary)
    await rows.first.locator("summary.row-menu-btn").click()
    await page.wait_for_timeout(600)
    assert await panel.get_attribute("hidden") is not None, (
        "klik na ⋯ summary otvoril detail panel (issue #340: guard summary padol)"
    )

    # Investigate vnútri riadku — POST + toast, NIE panel (guard: button)
    await rows.first.locator("button:has-text('Investigate')").click()
    await page.wait_for_timeout(1200)
    assert await panel.get_attribute("hidden") is not None, (
        "klik na Investigate otvoril detail panel (issue #340: guard button padol)"
    )

    # Klik na bunku riadku (mimo interaktívnych prvkov) panel OTVORÍ —
    # delegovaná udalosť "openDetail" (hx-trigger riadku) funguje.
    await page.keyboard.press("Escape")  # zavrie otvorené menu
    want = await rows.first.get_attribute("data-id")
    await rows.first.get_by_test_id("problem-row-verdict").click()
    await panel.wait_for(state="visible")
    await page.wait_for_function(
        """([testid, id]) => {
          const p = document.querySelector('[data-testid="' + testid + '"]');
          return !!p && p.getAttribute('hidden') === null && p.getAttribute('data-id') === id;
        }""",
        arg=[PANEL, want],
        timeout=5000,
    )


async def test_direct_get_problem_detail_without_hx_opens_panel(page):
    """(c) Priamy GET /problems/{id} bez HX → 200 celá stránka s otvoreným panelom."""
    await page.goto(BASE + "/problems" + FILTERS)
    rows = page.get_by_test_id(ROW)
    await rows.first.wait_for()
    pid = await rows.first.get_attribute("data-id")
    assert pid, "prvý problem-row nemá data-id"

    resp = await page.goto(BASE + "/problems/" + pid)
    assert resp is not None and resp.status == 200, (
        f"priamy GET /problems/{pid} nevrátil 200 (status={None if resp is None else resp.status})"
    )

    panel = page.get_by_test_id(PANEL)
    await panel.wait_for(state="visible")
    assert await panel.get_attribute("hidden") is None, "deep-link nenechal panel otvorený"
    assert await panel.get_attribute("data-id") == pid, (
        "panel v deep-linku neukazuje požadovaný problém"
    )
    # „celá stránka, nie fragment" = shell layout je prítomný (navigácia z layout.html)
    assert await page.get_by_test_id("nav-prehlad").count() > 0, (
        "deep-link nevrátil celú stránku (chýba shell navigácia)"
    )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #294/UI-9 S4: side-panel AK — j/j/Enter vyberie 3. riadok a panel nesie
# jeho data-id, filtre priority/time/limit zostávajú v URL; Esc schová panel a
# tabuľka má ≥ 95 % šírky kontajnera; priamy GET /problems/{id} bez HX = 200 celá
# stránka s otvoreným panelom; selektory výlučne data-testid)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
# (issue #340: test_row_menu_and_actions_do_not_open_panel — ⋯ summary ani
# Investigate vnútri riadku panel neotvorí (guard delegácie v app.js, žiadny eval
# pod CSP), klik na bunku riadku panel otvorí cez vlastnú udalosť "openDetail")
