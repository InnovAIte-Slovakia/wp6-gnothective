"""Problems list + filtre + row menu testy (P2, chain #128).
"""
from conftest import BASE


async def test_filter_selects_present(page):
    """Filtre sú selecty (State/Priority/Sort/Limit), nie free-text."""
    await page.goto(BASE + "/problems")
    for name in ("state", "priority", "sort", "limit"):
        assert await page.locator(f"select[name={name}]").count() == 1


async def test_priority_filter_chips_and_rows(page):
    """Filter P1 → odstrániteľný chip + prefiltrované riadky."""
    await page.goto(BASE + "/problems?priority=P1")
    chip = page.locator("a.filter-chip:has-text('priority: P1')")
    assert await chip.count() == 1
    rows = page.locator("main table tbody tr:has(a:has-text('detail'))")
    n = await rows.count()
    assert n >= 1  # demo seed má 1 P1


async def test_filter_chip_removable(page):
    """Klik na chip (celý link) zruší filter (priority z URL zmizne)."""
    await page.goto(BASE + "/problems?priority=P1")
    chip = page.locator("a.filter-chip:has-text('priority: P1')").first
    await chip.click()
    await page.wait_for_load_state("networkidle")
    assert "priority" not in page.url
    # chip po odstránení zmizol
    assert await page.locator("a.filter-chip:has-text('priority: P1')").count() == 0


async def test_row_menu_actions(page):
    """Row menu ⋯ obsahuje Investigate (TTL/Note), Acknowledge, Mute."""
    await page.goto(BASE + "/problems")
    menu = page.locator("details.row-menu").first
    await menu.locator("summary").click()
    body = await menu.inner_text()
    for action in ("Investigate", "Acknowledge", "Mute"):
        assert action in body, f"row menu neobsahuje {action}"
    # TTL + Note polia pre investigate sú v menu
    assert await menu.locator("input[name=ttl_hours]").count() >= 1
    assert await menu.locator("input[name=note], textarea[name=note]").count() >= 1


async def test_row_menu_investigate_idempotency_gate(page):
    """Investigate z row menu vyšle POST a toast (ok: aj idempotencia
    gate 'already running' = funkčná odozva, nie tiché zlyhanie)."""
    await page.goto(BASE + "/problems")
    menu = page.locator("details.row-menu").first
    await menu.locator("summary").click()
    responses = []
    page.on("response", lambda r: responses.append((r.status, r.url))
            if "/investigate" in r.url else None)
    await menu.locator("button:has-text('Investigate')").click()
    await page.wait_for_timeout(1500)
    inv = [r for r in responses if "investigate" in r[1]]
    assert inv, "Investigate POST neodišiel"
    status = inv[0][0]
    assert status in (200, 202, 409), f"neočakávaný status {status}"
    # toast viditeľný (success alebo gate hláska)
    toasts = await page.locator("#toast-stack .toast").count()
    assert toasts >= 1


async def test_detail_link_navigates(page):
    """detail link vedie na problem detail s hlavičkou."""
    await page.goto(BASE + "/problems")
    link = page.locator("main table tbody a:has-text('detail')").first
    await link.click()
    await page.wait_for_selector("h1:has-text('Problem detail')")
    assert "/problems/" in page.url


async def test_severity_state_chips_in_list(page):
    """Issue #292/UI-7: riadok už NEnesie state/severity chipy.

    Stĺpec State je odstránený; severity nesie P-band pruh (D1, text P1..P4)
    a verdict/inv sú badge bunky s vlastným data-testid. Test pôvodne strážil
    chipy — kontrakt sa zmenil, nie je to regresia.
    """
    await page.goto(BASE + "/problems")
    row = page.get_by_test_id("problem-row").first
    assert await row.count() == 1
    # starý kontrakt: žiadne chipy v riadku
    assert await row.locator(".chip").count() == 0
    # nový kontrakt: pruh P1..P4 + verdict + inv bunka (data-testid kontrakt)
    band = (await row.get_by_test_id("problem-row-band").inner_text()).strip()
    assert band.startswith("P"), f"band bunka = {band!r}, want P1..P4"
    assert "critical" not in band.lower(), "D1: UI nesmie zobrazovať 'critical'"
    assert await row.get_by_test_id("problem-row-verdict").count() == 1
    assert await row.get_by_test_id("problem-row-inv").count() == 1
    # State stĺpec v hlavičke neexistuje (issue #292 AK)
    head = [t.strip().upper() for t in await page.get_by_test_id("problems-head").locator("th").all_inner_texts()]
    assert "STATE" not in head, f"hlavička obsahuje State: {head}"


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
# (issue #292/UI-7: test_severity_state_chips_in_list — riadok už nemá state/severity
# chipy; nový kontrakt = P-band pruh P1..P4 + verdict/inv bunky s data-testid
# a hlavička bez stĺpca State)
