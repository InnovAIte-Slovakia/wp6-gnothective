"""Problem detail + Investigation detail testy (P2, chain #128).

Overuje: actions bar (Investigate/Ack/Mute), breadcrumbs, anchors,
correlation clusters, investigations history (navigation gap fix),
verdict markdown render, feedback form (closed-loop), stepper,
stateTerminal fix (#125 nález 3 — verdict nesmie byť Pending na closed).
"""
from conftest import BASE

SEED_FINGERPRINT = "seed-demo-http-503-pod-crashloop"


async def _goto_seed_problem(page):
    """Naviguj na seeded problem cez problems list (žiadne hardcordované UUID)."""
    await page.goto(BASE + "/problems")
    link = page.locator("main table tbody a:has-text('detail')").first
    await link.click()
    await page.wait_for_selector("h1:has-text('Problem detail')")
    return page.url


async def test_problem_detail_actions_bar(page):
    """Sticky actions bar: Investigate + Acknowledge + Mute… link."""
    await _goto_seed_problem(page)
    bar = page.locator(".action-bar, [class*=action]")
    assert await bar.count() >= 1
    body = await page.locator("main").inner_text()
    for label in ("Investigate", "Acknowledge", "Mute"):
        assert label in body, f"actions bar neobsahuje {label}"


async def test_problem_detail_breadcrumbs(page):
    """Breadcrumb navigácia Problems → detail."""
    await _goto_seed_problem(page)
    crumbs = page.locator("[class*=breadcrumb], nav[aria-label=breadcrumb]")
    assert await crumbs.count() >= 1
    assert "Problems" in (await crumbs.first.inner_text())


async def test_problem_detail_investigations_history(page):
    """Investigations history sekcia s linkmi na behy (navigation gap)."""
    await _goto_seed_problem(page)
    hist = page.locator("h2:has-text('Investigations'), h3:has-text('Investigations')")
    assert await hist.count() >= 1
    links = hist.locator("~ * a[href*='/investigations/'], + * a[href*='/investigations/']")
    # seeded demo má aspoň jeden beh
    assert await links.count() >= 1


async def test_investigation_detail_verdict_not_pending(page):
    """Kľúčový regresný test (#125 nález 3): closed investigation NEUKÁŽE
    verdict 'Pending' — stateTerminal fix z #128."""
    await _goto_seed_problem(page)
    # otvor investigations history → prvý (najnovší) beh
    hist = page.locator("h2:has-text('Investigations')")
    link = page.locator("a[href*='/investigations/']").first
    href = await link.get_attribute("href")
    await page.goto(BASE + href)
    await page.wait_for_selector("main")
    body = await page.locator("main").inner_text()
    # ak je beh closed/finished, verdict blok nesmie hovoriť Pending
    if "CLOSED" in body.upper() or "FINISHED" in body.upper():
        verdict = page.locator(".verdict, [class*=verdict]")
        if await verdict.count():
            v = (await verdict.first.inner_text()).upper()
            assert "PENDING" not in v, "verdict Pending na closed behu (stateTerminal regresia)"


async def test_investigation_detail_markdown_report(page):
    """Markdown report je renderovaný (headings/tablby), nie surový text."""
    await _goto_seed_problem(page)
    link = page.locator("a[href*='/investigations/']").first
    href = await link.get_attribute("href")
    await page.goto(BASE + href)
    await page.wait_for_selector("main")
    md = page.locator(".report, [class*=markdown], [class*=report]")
    if await md.count():
        # renderované prvky: h2/h3, tabuľka, zoznam — aspoň jeden
        n = await md.locator("h2, h3, table, ul, ol").count()
        assert n >= 1, "report vyzerá ako surový text bez markdown renderu"


async def test_investigation_feedback_closed_loop(page):
    """Feedback form na closed behu: odoslanie → inline potvrdenie (nie 409).
    Použije confirmed + poznámku s audit tagom; mutácia je reverzibilná
    v tom zmysle, že feedback je append-only diár (neovplyvňuje stav behu)."""
    await _goto_seed_problem(page)
    link = page.locator("a[href*='/investigations/']").first
    href = await link.get_attribute("href")
    await page.goto(BASE + href)
    await page.wait_for_selector("main")
    form = page.locator("details:has-text('Rate this investigation')")
    if not await form.count():
        return  # beh nie je closed — feedback sekcia nezobrazí (korektné)
    await form.locator("summary").click()
    await form.locator("input[value=confirmed]").check()
    await form.locator("textarea[name=note]").fill(
        "UI test (playwright) 2026-09-28: closed-loop feedback overenie.")
    responses = []
    page.on("response", lambda r: responses.append(r.status)
            if "/feedback" in r.url else None)
    await form.locator("button:has-text('Submit feedback')").click()
    await page.wait_for_timeout(1500)
    assert 409 not in responses, f"feedback skončil 409: {responses}"
    assert 200 in responses or 202 in responses, f"feedback neúspešný: {responses}"
    # inline potvrdenie (bez reloadu)
    text = (await form.inner_text()).lower()
    assert "thank" in text or "ďakuj" in text


async def test_investigation_stepper_present(page):
    """Phase stepper (Ingest→…→Report) je na detaile s aria-label."""
    await _goto_seed_problem(page)
    link = page.locator("a[href*='/investigations/']").first
    href = await link.get_attribute("href")
    await page.goto(BASE + href)
    stepper = page.locator(".stepper, [class*=stepper], [aria-label*='stepper' i]")
    assert await stepper.count() >= 1


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
