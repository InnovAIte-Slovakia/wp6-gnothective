"""Verdict-first tabuľka problémov (issue #292/UI-7).

Kontrakt riadku zoznamu problémov: severity pruh | Verdict | Inv | Zdroj/anchors
| Výskytov | Trend | Posledný. Stĺpec State je ODSTRÁNENÝ, fingerprint a score
žijú LEN v tooltipe riadku (nález B), ⚑ = čaká na review, „— inv" = bez
investigácie, trend „·0" = nula v oboch oknách.

Selektory sú VÝHRADNE data-testid (kontrakt markupu, nie CSS trieda ani text):
problems-head, problem-row, problem-row-band / -verdict / -inv / -anchors /
-trend. Riadok sa dohľadáva cez data-id (deterministické UUID seedu), ale
identita elementu ide cez data-testid.

Seed: tests/ui/fixtures/m7_seed.sql, sekcia 6 (UI-7) — tri critical+active
problémy, ktoré sú podľa D1 v P1, takže sú na prvej strane zoznamu:

  0701 anchors [ip 192.0.2.9, service api-gw] — klaster 1103 ⇒ verdict PROVEN,
       posledná investigácia 1225 (stav 'reported') ⇒ „▪ uzavretá", pending
       review bod 1507 ⇒ ⚑,
  0702 člen klastra 1103 ⇒ rovnaký verdict + ⚑, anchors [host],
  0703 bez klastra ⇒ žiadna investigácia ⇒ „— inv" + verdict „—", bez ⚑.
"""
import re

import pytest
from conftest import BASE

UI7_ANCHORS = "00000000-0000-7000-8000-000000000701"
UI7_PENDING = "00000000-0000-7000-8000-000000000702"
UI7_NOINV = "00000000-0000-7000-8000-000000000703"

# 16-hex fingerprint (MD5-ish tvar) sa v riadku NESMIE objaviť viditeľne.
HEX16 = re.compile(r"\b[0-9a-f]{16}\b")


async def _row(page, problem_id):
    """Locator riadku podľa data-id v množine data-testid="problem-row"."""
    rows = page.get_by_test_id("problem-row")
    for i in range(await rows.count()):
        cand = rows.nth(i)
        if await cand.get_attribute("data-id") == problem_id:
            return cand
    return None


async def _cell(row, name):
    """Bunka riadku podľa data-testid (problem-row-<name>)."""
    return row.get_by_test_id(f"problem-row-{name}")


async def _open(page, m7_seed):
    await page.goto(BASE + "/problems")


async def test_head_columns_verdict_first_no_state(page, m7_seed):
    """Hlavička: Verdict prvý, stĺpec State odstránený (issue #292 AK)."""
    await _open(page, m7_seed)
    head = page.get_by_test_id("problems-head")
    assert await head.count() == 1

    cells = [t.strip() for t in await head.locator("th").all_inner_texts()]
    assert cells, "hlavička tabuľky je prázdna"
    # Hlavičky renderuje CSS uppercase (text-transform) — porovnávame bez ohľadu
    # na veľkosť písmen, inak by test strážil štýl namiesto kontraktu.
    upper = [c.upper() for c in cells]
    # State stĺpec je preč (hlavička ani ktorákoľvek bunka ho už nenesie).
    assert "STATE" not in upper, f"hlavička stále obsahuje State: {cells}"
    # Verdict-first poradie: [pruh, Verdict, Inv, Zdroj/anchors, Výskytov, Trend, Posledný].
    assert upper[1] == "VERDICT", f"druhý stĺpec = {cells[1]!r}, want Verdict"
    assert upper[2] == "INV", f"tretí stĺpec = {cells[2]!r}, want Inv"
    assert "ANCHORS" in upper[3], f"štvrtý stĺpec = {cells[3]!r}, want Zdroj/anchors"
    assert upper[4] == "OCCURRENCES", f"piaty stĺpec = {cells[4]!r}"
    assert upper[5] == "TREND", f"šiesty stĺpec = {cells[5]!r}"
    assert upper[6] == "LAST SEEN", f"siedmy stĺpec = {cells[6]!r}"


async def test_fingerprint_and_score_only_in_row_title(page, m7_seed):
    """Nález B: fingerprint ani score nie sú viditeľné — len v title riadku."""
    await _open(page, m7_seed)
    rows = page.get_by_test_id("problem-row")
    total = await rows.count()
    assert total >= 1, "zoznam problémov je prázdny"

    for i in range(total):
        row = rows.nth(i)
        text = await row.inner_text()
        assert not HEX16.search(text), f"viditeľný 16-hex fingerprint v riadku: {text!r}"
        title = await row.get_attribute("title") or ""
        assert "fingerprint" in title, f"title riadku nenesie fingerprint: {title!r}"
        assert "score" in title, f"title riadku nenesie score: {title!r}"

    row = await _row(page, UI7_ANCHORS)
    assert row is not None, "seed riadok UI-7 (anchors) nie je v zozname"
    title = await row.get_attribute("title") or ""
    assert "gui-m7-seed/ui7/anchors" in title, f"fingerprint chýba v title: {title!r}"


async def test_anchors_cell_readable_ip_and_service(page, m7_seed):
    """Anchors [ip X, svc Y] ⇒ bunka „@X · Y" (nie surový JSON)."""
    await _open(page, m7_seed)
    row = await _row(page, UI7_ANCHORS)
    assert row is not None, "seed riadok UI-7 (anchors) nie je v zozname"

    cell = await _cell(row, "anchors")
    assert await cell.count() == 1
    raw = (await cell.inner_text()).strip()
    # Riadok 0701 je členom klastra s pending review bodom, takže bunka nesie
    # AJ marker ⚑ (samostatný leading znak) — text anchors sa overuje bez neho.
    flag = "⚑" in raw
    text = raw.replace("⚑", "").strip()
    assert text == "@192.0.2.9 · api-gw", f"anchors bunka = {raw!r}"
    assert flag, "pending review bod nemá v bunke anchors marker ⚑"
    title = await cell.get_attribute("title") or ""
    assert "ip: 192.0.2.9" in title and "service: api-gw" in title, f"title anchors = {title!r}"


async def test_pending_review_flag_marker(page, m7_seed):
    """Pending review bod ⇒ ⚑ v bunke anchors; riadok bez review ⚑ nemá."""
    await _open(page, m7_seed)

    pending = await _row(page, UI7_PENDING)
    assert pending is not None, "seed riadok UI-7 (pending) nie je v zozname"
    assert "⚑" in await (await _cell(pending, "anchors")).inner_text(), "pending review nemá ⚑"

    plain = await _row(page, UI7_NOINV)
    assert plain is not None, "seed riadok UI-7 (no-inv) nie je v zozname"
    assert "⚑" not in await (await _cell(plain, "anchors")).inner_text(), "riadok bez review nesie ⚑"


async def test_verdict_and_investigation_state_from_cluster(page, m7_seed):
    """Verdict + Inv stav idú z POSLEDNEJ investigácie klastra (K-12)."""
    await _open(page, m7_seed)

    row = await _row(page, UI7_ANCHORS)
    assert row is not None, "seed riadok UI-7 (anchors) nie je v zozname"

    verdict = (await (await _cell(row, "verdict")).inner_text()).strip()
    assert "PROVEN" in verdict, f"verdict bunka = {verdict!r}"

    inv = (await (await _cell(row, "inv")).inner_text()).strip()
    assert "closed" in inv, f"inv bunka = {inv!r} (stav 'reported' = prechodový pred-closed)"


async def test_no_investigation_dash(page, m7_seed):
    """Bez investigácie ⇒ „— inv" a prázdny verdict (—), nie falošný stav."""
    await _open(page, m7_seed)
    row = await _row(page, UI7_NOINV)
    assert row is not None, "seed riadok UI-7 (no-inv) nie je v zozname"

    inv = (await (await _cell(row, "inv")).inner_text()).strip()
    assert inv == "— inv", f"inv bunka = {inv!r}, want '— inv'"

    verdict = (await (await _cell(row, "verdict")).inner_text()).strip()
    assert verdict == "—", f"verdict bunka = {verdict!r}, want '—'"


async def test_trend_zero_glyph_and_tooltip(page, m7_seed):
    """Trend: „·0" pri nule v oboch oknách + tooltip „24h: n · pred. 24h: p"."""
    await _open(page, m7_seed)
    row = await _row(page, UI7_ANCHORS)
    assert row is not None, "seed riadok UI-7 (anchors) nie je v zozname"

    cell = await _cell(row, "trend")
    glyph = cell.locator("span")
    assert await glyph.count() == 1, "trend bunka nemá práve jeden glyf"
    text = (await glyph.inner_text()).strip()
    assert text == "·0", f"trend glyf = {text!r} (seed nemá orbit_event pre UI-7 fingerprint)"
    title = await glyph.get_attribute("title") or ""
    assert title == "24h: 0 · prev. 24h: 0", f"trend tooltip = {title!r}"


async def test_band_bar_and_row_height_32px(page, m7_seed):
    """P-band pruh v prvom stĺpci + riadok 32 px (prototyp v1.2)."""
    await _open(page, m7_seed)
    row = await _row(page, UI7_ANCHORS)
    assert row is not None, "seed riadok UI-7 (anchors) nie je v zozname"

    band = await _cell(row, "band")
    band_text = (await band.inner_text()).strip()
    assert band_text.startswith("P"), f"band bunka = {band_text!r}"
    assert "critical" not in band_text.lower(), "D1: UI nesmie zobrazovať 'critical'"

    box = await band.bounding_box()
    assert box is not None, "band bunka nemá layout box"
    assert abs(box["height"] - 32) <= 2, f"výška bunky = {box['height']}px, want 32px"

# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #347/ESCROW-04: RFC1918 → RFC5737 192.0.2.9 v seed komentári a dvoch anchors aserciach; seed m7 je už 192.0.2.9 od 34cc2e5, tento súbor bol posledná lockstep diera)
