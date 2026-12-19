"""Admin mutácie testy (P2, chain #128): maintenance toggle (reverzibilný),
audit log záznamy, admin layout (Runtime/Maintenance/Reprocess/Usage/Outbox).

Maintenance toggle vždy revertuje do pôvodného stavu (running),
aby demo stack ostal v konzistentnom stave pre ďalšie testy.
"""
from conftest import BASE


async def _open_fold(page, testid):
    """Otvorí zbalený <details> (issue #320: Usage/Audit sú v NOC Správe zbalené).

    Klik na <summary> je presne ten používateľský krok, ktorý by urobil operátor
    pred čítaním tabuliek; asercie na obsah tabuliek sa nemenia ani neoslabujú.
    """
    fold = page.get_by_test_id(testid)
    if not await fold.evaluate("d => d.open"):
        await fold.locator("summary").first.click()
    await fold.wait_for(state="visible")
    return fold


async def test_admin_sections_present(page):
    """Admin page: Runtime, Maintenance, Reprocess, Usage, Audit log, Outbox."""
    await page.goto(BASE + "/admin")
    for h in ("Runtime", "Maintenance", "Reprocess", "Usage",
              "Audit log", "Outbox"):
        assert await page.locator(f"h2:has-text('{h}')").count() >= 1, f"sekcia {h} chýba"


async def test_maintenance_toggle_and_revert(page):
    """Maintenance pause → running revert; checkbox odráža stav (#125 nález 1:
    checkbox nesmie byť hardcoded checked pri running)."""
    await page.goto(BASE + "/admin")
    state = page.locator("h2:has-text('Maintenance') + p, "
                         "h2:has-text('Maintenance') ~ p").first
    box = page.locator("input[type=checkbox][name=enabled], "
                       "h2:has-text('Maintenance') ~ form input[type=checkbox]").first
    initial = (await state.inner_text()).lower()
    assert "running" in initial or "paused" in initial
    # checkbox musí sedieť na stav (running → unchecked) — #125 nález 1 fix
    checked = await box.is_checked()
    assert checked == ("paused" in initial), \
        f"checkbox checked={checked} ale stav={initial} (#125 nález 1)"

    # toggle na opačný stav
    if checked:
        await box.uncheck()
    else:
        await box.check()
    responses = []
    page.on("response", lambda r: responses.append(r.status)
            if "/admin/maintenance" in r.url else None)
    await page.locator("button:has-text('Apply')").first.click()
    await page.wait_for_timeout(1500)
    assert responses, "maintenance POST neodišiel"
    await page.reload()
    now = (await page.locator("h2:has-text('Maintenance') ~ p").first.inner_text()).lower()
    flipped = "paused" in now
    assert flipped != ("paused" in initial), "maintenance stav sa nezmenil"

    # revert do pôvodného
    box2 = page.locator("h2:has-text('Maintenance') ~ form input[type=checkbox]").first
    if await box2.is_checked():
        await box2.uncheck()
    else:
        await box2.check()
    await page.locator("button:has-text('Apply')").first.click()
    await page.wait_for_timeout(1500)
    await page.reload()
    final = (await page.locator("h2:has-text('Maintenance') ~ p").first.inner_text()).lower()
    assert ("paused" in final) == ("paused" in initial), "maintenance revert zlyhal"


async def test_audit_log_records_mutations(page):
    """Audit log zachytáva POST mutácie (predchádzajúci maintenance toggle)."""
    await page.goto(BASE + "/admin")
    fold = await _open_fold(page, "admin-audit-fold")
    table = fold.locator("table").first
    first = await table.locator("tbody tr td:nth-child(4)").first.inner_text()
    assert "/admin/maintenance" in first or "maintenance" in first.lower()


async def test_usage_token_tables(page):
    """Usage sekcia: tokens per day + per model tabuľky (aj empty state)."""
    await page.goto(BASE + "/admin")
    await _open_fold(page, "admin-usage-fold")
    body = await page.locator("main").inner_text()
    assert "Tokens per day" in body
    assert "Tokens per model" in body


async def test_outbox_section_shows_pending(page):
    """Outbox sekcia: pending count + dependency state tabuľka."""
    await page.goto(BASE + "/admin")
    out = page.locator("h2:has-text('Outbox') + *, h2:has-text('Outbox') ~ *").first
    body = await page.locator("main").inner_text()
    assert "pending" in body.lower()
    assert "db" in body.lower()


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #320/UI-25: Usage a Audit log sú zbalené v <details> — _open_fold otvorí disclosure klikom na <summary>; audit tabuľka sa hľadá vo vlastnom folde [data-testid=admin-audit-fold] namiesto `h2 ~ table` (h2 je teraz label summary); asercie na obsah tabuliek nezmenené)
