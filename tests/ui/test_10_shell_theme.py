"""Shell, auth a theme testy (P1 functionality, chain #127).

Pokrýva: login redirect, nav user dropdown + Sign out, health chip v
navigácii, theme toggle dark↔light + perzistencia cez reload, aktívny
nav stav (aria-current), footer shortcuts hint.

Selektory zodpovedajú layout.html / nav_health.html (chain #127).
"""
from conftest import BASE


async def test_login_required_redirect(pw):
    """Anonymný request na / skončí na Keycloak login page."""
    browser = await pw.chromium.launch(headless=True)
    ctx = await browser.new_context()
    page = await ctx.new_page()
    await page.goto(BASE + "/")
    await page.wait_for_selector("input[name=username]", timeout=20000)
    assert "realms" in page.url
    await ctx.close()
    await browser.close()


async def test_shell_after_login(page):
    """Prihlásený shell: 4 taby (v1.2, issue #289), user dropdown, health chip, footer."""
    # shell v1.2 = práve 4 taby; staré odkazy Kvalita/Admin z nav zmizli
    tabs = page.locator("header.topbar nav a[data-testid^='nav-']")
    assert await tabs.count() == 4, f"nav má mať práve 4 taby, got {await tabs.count()}"
    for testid in ("nav-prehlad", "nav-problemy", "nav-review", "nav-sprava"):
        assert await page.locator(f"nav a[data-testid='{testid}']").count() == 1
    # user dropdown: summary s emailom, vnútri Sign out submit
    user = page.locator("details.user-menu")
    assert await user.count() == 1
    await user.locator("summary").click()
    assert await user.locator("button.user-logout:has-text('Sign out')").count() == 1
    # health chip = role=status s dependency doty (glyf + viditeľný názov)
    health = page.locator(".health-chip[role=status]")
    assert await health.count() >= 1
    text = (await health.inner_text()).lower()
    assert "db" in text
    # footer shortcuts hint
    assert await page.locator("footer button[data-open-cheatsheet]").count() == 1


async def test_nav_active_state(page):
    """Aktívny view má aria-current=page (presne jeden)."""
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table")
    active = page.locator("header.topbar nav a[aria-current='page']")
    assert await active.count() == 1
    # case-insensitive: taby sú CSS uppercase (UI-20 #315, precedens test_61:77)
    assert (await active.inner_text()).strip().lower().startswith("problems")


async def test_theme_toggle_and_persistence(page):
    """Toggle dark→light→dark: data-theme + cookie perzistencia cez reload."""
    await page.goto(BASE + "/")
    html = page.locator("html")
    initial = await html.get_attribute("data-theme") or "dark"
    other = "light" if initial == "dark" else "dark"
    # dropdown otvor, toggle = form POST /theme s hidden inputom opačnej témy
    await page.locator("details.user-menu summary").click()
    form = page.locator("form.theme-toggle")
    hidden = await form.locator("input[name=theme]").input_value()
    assert hidden == other
    await form.locator("button.theme-btn").click()
    await page.wait_for_load_state("networkidle")
    assert (await html.get_attribute("data-theme")) == other
    # perzistencia cez reload
    await page.reload()
    assert (await html.get_attribute("data-theme")) == other
    # revert na pôvodnú (default pre ďalšie testy)
    await page.locator("details.user-menu summary").click()
    await page.locator("form.theme-toggle button.theme-btn").click()
    await page.wait_for_load_state("networkidle")
    assert (await html.get_attribute("data-theme")) == initial


async def test_health_chip_dep_dots_and_outbox(page):
    """Health chip: data-health-dep doty (≥4) + outbox badge podľa roly.

    Issue #337: outbox badge ostáva viditeľný pre VŠETKY roly (count +
    data-outbox-pending), ale odkaz na /admin nesie len admin+ — nižšia rola
    by na /admin dostala 403 (mŕtvy klik), preto renderuje neodkazový
    indikátor. Rolu čítame z layout guttera `.user-role` (kanonické meno
    úrovne viewer/editor/admin). Default fixture je jeden Keycloak user
    (GNOT_UI_USER), takže test asertuje vetvu, ktorú má k dispozícii;
    viewer vetvu pokrýva Go test TestGUINavHealth_OutboxBadgeNonLinkBelowAdmin
    (dev KC nemá viewer usera v demo sade — pozri test_73 precedent).
    """
    chip = page.locator(".health-chip")
    dots = chip.locator("[data-health-dep]")
    n = await dots.count()
    assert n >= 4, f"expected ≥4 dep dots, got {n}"
    badge = chip.locator(".outbox-badge")
    assert await badge.count() == 1
    # outbox počet je číslo (data-outbox-pending) — atribút drží obe vetvy
    pend = await badge.get_attribute("data-outbox-pending")
    assert pend is not None and pend.strip().isdigit()
    role = (await page.locator(".user-menu .user-role").text_content() or "").strip().lower()
    if role == "admin":
        assert await chip.locator("a.outbox-badge").count() == 1, (
            "admin: outbox badge má byť odkaz na /admin"
        )
        assert await badge.get_attribute("href") == "/admin"
    else:
        assert role in ("viewer", "editor"), f"neznáma rola v gutteri: {role!r}"
        assert await chip.locator("a.outbox-badge").count() == 0, (
            f"rola {role}: badge nesmie byť <a> — /admin je admin-only (issue #337)"
        )
        assert await badge.get_attribute("href") is None, (
            f"rola {role}: badge nesmie niesť href — žiadny mŕtvy klik na 403"
        )


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
# (issue #289/UI-4: existujuci shell test prepnuty na 4-tab kontrakt (data-testid nav-*, Problemy label))
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #315/UI-20: test_nav_active_state — porovnanie labelu case-insensitive; taby sú od UI-20 CSS uppercase (AC2), Playwright inner_text vracia RENDEROVANÝ text, takže 'PROBLEMS' nikdy nezačína na 'Problems'; rovnaký precedens ako test_61:77)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
# (issue #337: test_health_chip_dep_dots_and_outbox je role-conditionálny — badge
# vždy viditeľný s data-outbox-pending; admin ⇒ <a href="/admin">, viewer/editor ⇒
# neodkazový indikátor bez href; rola z .user-menu .user-role; viewer vetvu kryje
# Go TestGUINavHealth_OutboxBadgeNonLinkBelowAdmin, lebo dev KC nemá viewer usera)
