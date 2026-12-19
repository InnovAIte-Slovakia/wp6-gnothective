"""P-band KPI pravdivé počty (issue #291 / UI-6 → rad 5 podľa #301 / UI-16).

Akceptačné kritériá, ktoré tento súbor stráži po preklopení KPI radu na 5 kariet
(P1 active · P2 active · Review pending · Running investigations · Verdicty dnes):
  (a) text `[data-testid="kpi-p1"]` == COUNT(*) P1 podľa D1 (band CASE nad
      percentileBandWindow populáciou, rovnaký predikát ako zoznam
      /problems?state=active&priority=P1) — žiadny LIMIT sa do počtu nesmie
      premietnuť (D3 zákaz vzoru len(list) pri guiDashboardListLimit=10).
  (b) P1+P2+P3+P4 == celkový počet aktívnych problémov (D1 pokrýva každý riadok).
      P3 a P4 už NIE sú samostatné karty ani testidy — #301 bod 3 ich zložil do
      sublabelu karty P2 („P3 X · P4 Y · z N"), takže sa čítajú odtiaľ; hodnoty
      sa stále porovnávajú s DB (D3), nikdy nie s počtom riadkov zoznamu.
  (c) P1 karta nesie sublabel „nové P1 24h: X (pred. 24h: Y)" (D2) a slovo
      „critical" sa v KPI stripe nevyskytuje (prototypová chyba K-9).

Selektory výlučne data-testid (žiadne CSS triedy ani text). Jediná výnimka je
rozbor sublabelu karty P2 — P3/P4 vlastný testid nemajú (fold do karty P2).
"""

import re

from conftest import BASE, db_count

# P2_SUBLABEL_RE — sublabel karty P2 podľa #301 bod 3: „P3 <n> · P4 <n> · z <n>"
# (guiDashboardKPI, internal/api/gui_data.go). Poradie aj oddeľovače sú súčasťou
# kontraktu karty; text sa NESKRATKUJE cez HTML, číta sa inner_text karty.
P2_SUBLABEL_RE = re.compile(r"P3 (\d+) · P4 (\d+) · of (\d+)")

# P-band testidy #291 (pband-p1..p4) — po #301 ich nahrádzajú karty radu 5
# (kpi-p1..kpi-verdicts-dnes); prítomnosť starého testidu = regresia layoutu.
LEGACY_PBAND_TESTIDS = ("pband-p1", "pband-p2", "pband-p3", "pband-p4")

# D1 P-band — doslovná replika internal/store/repo_readapi.go (band_pop CTE +
# pBandCaseSQL). Počítadlo je ZÁMERNE obmedzené na state='active', lebo KPI
# karta odkazuje na /problems?state=active&priority=P1 (D3: číslo je COUNT(*)
# nad tým istým predikátom ako zoznam). Rank populácia zostáva state<>'resolved'
# a last_seen v 7d okne — to definuje band, nie rozsah počítadla.
D1_P1_ACTIVE_SQL = """
WITH band_pop AS (
	SELECT id,
	       (ROW_NUMBER() OVER (ORDER BY priority_score DESC NULLS LAST, fingerprint) - 1)::float8
	         / COUNT(*) OVER () AS rank
	FROM problem_instance
	WHERE state <> 'resolved' AND last_seen >= now() - interval '7 days'
)
SELECT count(*)
FROM problem_instance p
LEFT JOIN band_pop b ON b.id = p.id
WHERE p.state = 'active'
  AND CASE
	WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
	WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
	WHEN p.severity_median = 'medium' THEN 'P3'
	ELSE 'P4' END = 'P1'
"""


async def test_kpi_p1_text_equals_d1_count(page, m7_seed):
    """(a) kpi-p1 == COUNT(*) D1 P1 (bez capu 10)."""
    want = db_count(D1_P1_ACTIVE_SQL)
    assert want > 10, f"seed: D1 P1 = {want}, AK issue #291 žiada > 10"

    await page.goto(BASE + "/")
    el = page.locator('[data-testid="kpi-p1"]')
    await el.wait_for()
    got = (await el.inner_text()).strip()
    assert got == str(want), (
        f"kpi-p1 = {got!r}, DB COUNT(*) D1 P1 = {want} — cap 10 alebo iný "
        f"predikát presiakol do KPI (nález A, D3)"
    )


async def test_kpi_pband_counts_sum_to_active_total(page, m7_seed):
    """(b) P1+P2+P3+P4 == celkový počet aktívnych (D1 pokrýva každý riadok).

    P3/P4/total nesie sublabel karty P2 (#301 bod 3) — staré testidy pband-pN
    po preklopení layoutu neexistujú, preto sa čítajú z karty P2 a overuje sa
    aj to, že legacy testidy sú preč (regresia by vrátila dve pravdy naraz).
    """
    active = db_count("SELECT count(*) FROM problem_instance WHERE state = 'active'")
    await page.goto(BASE + "/")

    for legacy in LEGACY_PBAND_TESTIDS:
        n = await page.locator(f'[data-testid="{legacy}"]').count()
        assert n == 0, (
            f"legacy testid {legacy!r} sa v prehľade stále nachádza ({n}×) — "
            f"#301 bod 3 zložil P3/P4 do karty P2, duplicitné zobrazenie = dve pravdy"
        )

    p1_el = page.locator('[data-testid="kpi-p1"]')
    await p1_el.wait_for()
    p1 = int((await p1_el.inner_text()).strip())
    p2_el = page.locator('[data-testid="kpi-p2"]')
    p2 = int((await p2_el.inner_text()).strip())

    p2_card = page.locator('[data-testid="kpi-p2-card"]')
    await p2_card.wait_for()
    card_text = await p2_card.inner_text()
    parsed = P2_SUBLABEL_RE.search(card_text)
    assert parsed, (
        f"karta P2 nemá sublabel „P3 <n> · P4 <n> · z <n>“ (#301 bod 3): {card_text!r}"
    )
    p3, p4, total = (int(g) for g in parsed.groups())

    values = {"p1": p1, "p2": p2, "p3": p3, "p4": p4}
    assert sum(values.values()) == active, (
        f"P-band súčet {values} != aktívnych {active} (D1 musí pokryť každý riadok)"
    )
    assert total == active, (
        f"karta P2: total v sublibere = {total}, DB COUNT(*) aktívnych = {active} "
        f"(D3: číslo musí byť pravdivý počet, nie počet riadkov ukážky)"
    )


async def test_kpi_p1_sublabel_windows_no_critical(page, m7_seed):
    """(c) sublabel „nové P1 24h: … (pred. 24h: …)" (D2), bez slova critical (K-9)."""
    await page.goto(BASE + "/")
    card = page.locator('[data-testid="kpi-p1-card"]')
    await card.wait_for()
    text = await card.inner_text()
    assert "new P1 24h:" in text, f"P1 karta nemá D2 okno novej P1: {text!r}"
    assert "prev. 24h:" in text, f"P1 karta nemá predchádzajúce 24h okno: {text!r}"
    assert "critical" not in text.lower(), f"slovo critical v P1 karte (K-9): {text!r}"



# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #301/UI-16: test_63 zladenie s KPI radom 5 — P3/P4/total sa čítajú zo
# sublabelu karty P2 („P3 X · P4 Y · z N"), legacy testidy pband-p1..p4 musia byť
# preč, párové asercie voči DB (D3) ostávajú: hodnoty nikdy nie len(list))
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
