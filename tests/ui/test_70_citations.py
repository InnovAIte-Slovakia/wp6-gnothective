"""Klikateľné citácie a receipt dôkazov v detaile investigácie (issue #300/UI-15).

Akceptačné kritériá issue #300 (verbatim) a ich pokrytie:
  (1) „každá citácia = chip (tool + ts) otvárajúci excerpt dôkazu tej istej
      investigácie; surové UUID v texte zmiznú" —
      test_first_chip_opens_evidence_popover (klik na prvý cit-chip → popover
      m7-evidence-pop s tool/ts/id vlastného dôkazu) a
      test_claim_text_has_no_raw_uuid (text claimov bez UUID regexu — chipy
      nesú tool + čas, UUID ostáva len v atribútoch).
  (2) „popover zatvára Esc a klik mimo + fokus sa vráti na chip" —
      test_escape_closes_popover_and_returns_focus a
      test_click_outside_closes_popover.
  (3) „cudzí/chýbajúci dôkaz = neaktívny chip „dôkaz nedostupný" (Blok K:
      excerpt cudzieho dôkazu sa NIKDY nezobrazí)" —
      test_foreign_evidence_chip_is_inactive.
  (4) „receipt panel zoradený podľa ts (čas · tool · excerpt 1 riadok), rovnaké
      popover zapojenie ako chip" — test_receipt_panel_rows_sorted_by_ts.

Selektory sú VÝHRADNE data-testid (kebab-case): cit-chip, cit-unavailable,
claims-section, receipt-panel, receipt-row, inv-evidence-slot + prevzaté
m7-evidence-* z UI-11 (popover excerptu) a hyp-* z UI-14. Žiadne CSS triedy
ani text selectory; inner_text sa číta ako HODNOTA, nikdy nie ako selektor.

Seed (fixtures/m7_seed.sql, sekcia 8 + issue #300): investigácia 1225 =
report 1601 s dvomi claimmi — claim1 cituje VLASTNÝ dôkaz 1325 (orbit_query,
ts now()−5 h), claim2 cituje CUDZÍ dôkaz 1302 (patrí investigácii 1202) ⇒
neaktívny chip; hypotézy 1701 (PROVEN, evidence 1325) a 1702 (ELIMINATED,
eliminated_by 1325). Receipt panel investigácie 1225 má preto jediný riadok
(1325) — zoradenie je triviálne, overuje sa prítomnosť a obsah riadku.

Testy sa v tomto issue NESPÚŠŤAJÚ (žiadny live stack) — zapisujú sa pre
verifier fázu; conftest drží base URL v GNOT_UI_BASE.
"""

import re

from conftest import BASE

INV = "00000000-0000-7000-8000-000000001225"
EV_OWN = "00000000-0000-7000-8000-000000001325"
EV_FOREIGN = "00000000-0000-7000-8000-000000001302"

CIT_CHIP = "cit-chip"
CIT_UNAVAILABLE = "cit-unavailable"
CLAIMS_SECTION = "claims-section"
RECEIPT_PANEL = "receipt-panel"
RECEIPT_ROW = "receipt-row"
EVIDENCE_SLOT = "inv-evidence-slot"
EVIDENCE_POP = "m7-evidence-pop"
EVIDENCE_TOOL = "m7-evidence-tool"
EVIDENCE_TS = "m7-evidence-ts"
EVIDENCE_ID = "m7-evidence-id"

UUID_RE = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-")
DASH = "\u2014"


async def _open_detail(page):
    """Otvorí detail investigácie 1225 (seed M7) a vráti responses."""
    return await page.goto(f"{BASE}/investigations/{INV}")


async def _first_chip(page):
    """Prvý cit-chip (claim1 → vlastný dôkaz 1325); wait_for = stránka hotová."""
    chip = page.get_by_test_id(CIT_CHIP).first
    await chip.wait_for()
    return chip


async def test_first_chip_opens_evidence_popover(page, m7_seed):
    """(1) klik na prvý cit-chip → popover excerptu vlastného dôkazu 1325."""
    await _open_detail(page)
    chip = await _first_chip(page)
    assert await chip.get_attribute("data-evidence-id") == EV_OWN, (
        "prvý cit-chip nemá citovať vlastný dôkaz 1325 (seed claim1)"
    )
    await chip.click()
    pop = page.get_by_test_id(EVIDENCE_POP)
    await pop.wait_for()
    tool = (await page.get_by_test_id(EVIDENCE_TOOL).inner_text()).strip()
    assert tool == "orbit_query", f"popover tool = {tool!r}, čakám orbit_query (seed dôkaz 1325)"
    ts = (await page.get_by_test_id(EVIDENCE_TS).inner_text()).strip()
    assert ts, "popover nemá čas dôkazu (m7-evidence-ts je prázdny)"
    ev_id = (await page.get_by_test_id(EVIDENCE_ID).inner_text()).strip()
    assert ev_id == EV_OWN, f"popover id = {ev_id!r}, čakám {EV_OWN} (excerpt TEJ istej investigácie)"
    assert await pop.get_attribute("data-investigation") == INV, (
        "popover nemá data-investigation väzbu na 1225 (Blok K: cudzí excerpt sa nepožičiava)"
    )


async def test_claim_text_has_no_raw_uuid(page, m7_seed):
    """(1) claim texty neobsahujú surové UUID — citácia je chip (tool + čas)."""
    await _open_detail(page)
    section = page.get_by_test_id(CLAIMS_SECTION)
    await section.wait_for()
    text = await section.inner_text()
    assert not UUID_RE.search(text), (
        f"claims-section stále nesie surové UUID: {UUID_RE.findall(text)!r} — citácia má byť chip"
    )
    assert await page.get_by_test_id(CIT_CHIP).count() > 0, "claims sekcia nemá ani jeden cit-chip"


async def test_escape_closes_popover_and_returns_focus(page, m7_seed):
    """(2) Esc zavrie popover a fokus sa vráti na pôvodný chip (a11y)."""
    await _open_detail(page)
    chip = await _first_chip(page)
    await chip.click()
    await page.get_by_test_id(EVIDENCE_POP).wait_for()
    await page.keyboard.press("Escape")
    slot = page.get_by_test_id(EVIDENCE_SLOT)
    await page.wait_for_function(
        "el => el.childElementCount === 0",
        arg=await slot.element_handle(),
        timeout=5000,
    )
    focused_id = await page.evaluate(
        "() => { const a = document.activeElement;"
        " return a ? (a.getAttribute('data-evidence-id') || '') : ''; }"
    )
    assert focused_id == EV_OWN, (
        f"po Esc fokus = {focused_id!r}, čakám pôvodný cit-chip (data-evidence-id {EV_OWN})"
    )


async def test_click_outside_closes_popover(page, m7_seed):
    """(2) klik mimo slotu a chipu zavrie popover."""
    await _open_detail(page)
    chip = await _first_chip(page)
    await chip.click()
    await page.get_by_test_id(EVIDENCE_POP).wait_for()
    await page.get_by_test_id(RECEIPT_PANEL).click(position={"x": 1, "y": 1})
    slot = page.get_by_test_id(EVIDENCE_SLOT)
    await page.wait_for_function(
        "el => el.childElementCount === 0",
        arg=await slot.element_handle(),
        timeout=5000,
    )
    assert await page.get_by_test_id(EVIDENCE_POP).count() == 0, (
        "po kliku mimo slotu ostal popover v DOM (má sa zavrieť)"
    )


async def test_foreign_evidence_chip_is_inactive(page, m7_seed):
    """(3) cudzí dôkaz (1302, patrí inv 1202) = neaktívny chip „dôkaz nedostupný"."""
    await _open_detail(page)
    chip = page.get_by_test_id(CIT_UNAVAILABLE)
    await chip.wait_for()
    assert await chip.get_attribute("data-evidence-id") == EV_FOREIGN, (
        "neaktívny chip nemá cudzí dôkaz 1302 (seed claim2)"
    )
    text = (await chip.inner_text()).strip()
    assert "evidence unavailable" in text, f"neaktívny chip nemá text „evidence unavailable\": {text!r}"
    assert await chip.get_attribute("hx-get") is None, (
        "neaktívny chip má hx-get — cudzí excerpt sa NIKDY nesmie dať otvoriť (Blok K)"
    )
    await chip.click()
    slot = page.get_by_test_id(EVIDENCE_SLOT)
    assert await slot.evaluate("el => el.childElementCount") == 0, (
        "klik na neaktívny chip otvoril popover (slot nie je prázdny)"
    )


async def test_receipt_panel_rows_sorted_by_ts(page, m7_seed):
    """(4) receipt panel: riadok na dôkaz, čas · tool · excerpt, rovnaký popover."""
    await _open_detail(page)
    panel = page.get_by_test_id(RECEIPT_PANEL)
    await panel.wait_for()
    rows = page.get_by_test_id(RECEIPT_ROW)
    assert await rows.count() >= 1, "receipt panel nemá ani jeden riadok (seed 1225 má dôkaz 1325)"
    first = rows.first
    assert await first.get_attribute("data-evidence-id") == EV_OWN, (
        "prvý receipt riadok nemá dôkaz 1325 (jediný dôkaz investigácie 1225)"
    )
    text = await first.inner_text()
    assert "orbit_query" in text, f"receipt riadok nemá tool orbit_query: {text!r}"
    assert DASH not in text.split("orbit_query", 1)[1], (
        f"receipt riadok nemá excerpt (úprimné „—\" namiesto 1-riadkového excerptu): {text!r}"
    )
    await first.click()
    pop = page.get_by_test_id(EVIDENCE_POP)
    await pop.wait_for()
    assert (await page.get_by_test_id(EVIDENCE_ID).inner_text()).strip() == EV_OWN, (
        "klik na receipt riadok neotvoril excerpt toho istého dôkazu"
    )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #300/UI-15: test_70_citations.py — 6 async testov: chip → popover vlastného
# dôkazu (tool/ts/id + data-investigation), čistota claim textov (žiadne UUID), Esc
# s návratom fokusu, klik mimo zavrie, cudzí dôkaz = neaktívny chip bez hx-get,
# receipt panel riadok s tool + excerptom a rovnakým popover zapojením; selektory
# výlučne data-testid, žiadne CSS triedy; NESPUSTENÉ — verifier fáza)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
