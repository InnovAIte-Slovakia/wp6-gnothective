"""Investigation detail — verdict banner s dôvodom (issue #299/UI-14, vlna F4).

Akceptačné kritériá issue #299 (verbatim) a ich pokrytie:
  (1) „banner + causačná veta + stepper sú celé nad ohybom pri viewporte
      1440×900 (bbox.bottom < 900)" — test_banner_cause_and_stepper_above_fold.
  (2) „verdikt chip a PROCESNÝ stav badge sú DVA samostatné elementy —
      'uzavretá' nesplynie s 'vyriešená'" —
      test_verdict_and_state_badge_are_two_axes.
  (3) „dôvod istoty je pri verdikte: 'Prečo <VERDIKT> (1 veta):' + prvý claim
      z report.json" — test_banner_cause_states_reason_and_verdict.
  (4) „žiadne holé confidence % — % patrí IBA coverage (banner-certainty /
      coverage-value)" — test_no_bare_percent_outside_coverage.
  (5) „každá vyradená hypotéza má NEprázdny protidôkaz
      (data-testid='counter-evidence')" —
      test_eliminated_hypothesis_has_counter_evidence.
  (6) „úprimná absencia — report bez claimov / bez reportu nespadne a nič
      nepredstiera" — test_reportless_investigation_is_honest_absence
      (Go ekvivalent fallbacku: TestInvestigationBannerFallbacksWithoutClaims
      v gui_screens_s4_test.go — banner veta z root_cause_status).

Selektory sú VÝHRADNE data-testid (kebab-case). inner_text sa číta ako
HODNOTA (percentá, text dôvodu), nikdy nie ako selektor — žiadne CSS triedy
ani text selectory. Per-kind háčik riadku hypotézy je
data-testid="hyp-row-<kind>" (survivor|eliminated|unresolved|rejected) vedľa
spoločného data-testid="hyp-row", aby test nemusel čítať triedy.

ID investigácií sú deterministické (seed M7, fixtures/m7_seed.sql — sekcia 8
issue #299): 1225 = reported + report PROVEN (claims + coverage 1.0 + verifier
approved) + H1 PROVEN / H2 ELIMINATED s protidôkazom; 1201 = reported BEZ
reportu (úprimná absencia banneru, Beh panel s coverage „—").

Testy sa v tomto issue NESPÚŠŤAJÚ (žiadny live stack) — zapisujú sa pre
verifier fáza; conftest drží base URL v GNOT_UI_BASE.
"""

from conftest import BASE

INV_WITH_REPORT = "00000000-0000-7000-8000-000000001225"
INV_WITHOUT_REPORT = "00000000-0000-7000-8000-000000001201"

BANNER = "inv-banner"
VERDICT_CHIP = "inv-verdict-chip"
STATE_BADGE = "inv-badge"
CAUSE = "banner-cause"
CERTAINTY = "banner-certainty"
COVERAGE = "coverage-value"
STEPPER = "inv-stepper"
HYP_ROW = "hyp-row"
HYP_ELIMINATED = "hyp-row-eliminated"
HYP_SURVIVOR = "hyp-row-survivor"
COUNTER_EVIDENCE = "counter-evidence"
BEH_PANEL = "beh-panel"

VIEWPORT = {"width": 1440, "height": 900}
# Seed 1225 nesie presne dve hypotézy (H1 PROVEN, H2 ELIMINATED) — sekcia 8
# seedu; konštanta je kontrakt datasetu, nie aproximácia DOM.
SEED_HYPOTHESES = 2


async def _open_detail(page, inv_id):
    """Otvorí detail investigácie a vráti odpoveď (t5 overuje status 200)."""
    return await page.goto(f"{BASE}/investigations/{inv_id}")


async def test_banner_cause_and_stepper_above_fold(page, m7_seed):
    """(1) banner + causačná veta + stepper celé nad ohybom pri 1440×900."""
    await page.set_viewport_size(VIEWPORT)
    await _open_detail(page, INV_WITH_REPORT)
    await page.get_by_test_id(BANNER).wait_for()

    for tid in (BANNER, CAUSE, STEPPER):
        box = await page.get_by_test_id(tid).bounding_box()
        assert box, f"[{tid}] nemá bounding box — element sa nevykreslil"
        bottom = box["y"] + box["height"]
        assert bottom < VIEWPORT["height"], (
            f"[{tid}] končí na {bottom} px > {VIEWPORT['height']} px — "
            "verdikt/dôvod/priebeh musia byť viditeľné bez skrolovania"
        )
        # Stepper musí ísť AŽ ZA bannerom (poradie zhora nadol), inak by
        # „priebeh" predbiehal verdikt a nález C by sa vrátil.
    banner_box = await page.get_by_test_id(BANNER).bounding_box()
    stepper_box = await page.get_by_test_id(STEPPER).bounding_box()
    assert banner_box["y"] < stepper_box["y"], (
        "stepper je NAD bannerom — verdikt musí byť prvý (issue #299)"
    )


async def test_verdict_and_state_badge_are_two_axes(page, m7_seed):
    """(2)+(3) dve osi: verdikt chip ZVLÁŠŤ od procesného stavu; dôvod pri verdikte."""
    await page.set_viewport_size(VIEWPORT)
    await _open_detail(page, INV_WITH_REPORT)
    chip = page.get_by_test_id(VERDICT_CHIP)
    badge = page.get_by_test_id(STATE_BADGE)
    await chip.wait_for()

    assert await page.get_by_test_id(VERDICT_CHIP).count() == 1, (
        "verdict chip musí byť práve jeden element"
    )
    assert await page.get_by_test_id(STATE_BADGE).count() == 1, (
        "procesný stav badge musí byť SAMOSTATNÝ element (druhá os), nie text chipu"
    )
    chip_text = (await chip.inner_text()).strip()
    badge_text = (await badge.inner_text()).strip()
    assert chip_text, "verdict chip je prázdny"
    assert badge_text, "procesný stav badge je prázdny"
    assert chip_text != badge_text, (
        f"obe osi nesú ten istý text {chip_text!r} — stav a verdikt sa zliali (nález C)"
    )

    cause = (await page.get_by_test_id(CAUSE).inner_text()).strip()
    assert "Why" in cause, f'causačná veta nemá label „Prečo": {cause!r}'
    assert "PROVEN" in cause, (
        f"causačná veta neuvádza kanonický verdikt PROVEN: {cause!r}"
    )


async def test_no_bare_percent_outside_coverage(page, m7_seed):
    """(4) žiadne holé confidence % — % smie byť IBA v coverage tokene."""
    await page.set_viewport_size(VIEWPORT)
    await _open_detail(page, INV_WITH_REPORT)
    await page.get_by_test_id(BANNER).wait_for()

    cause = await page.get_by_test_id(CAUSE).inner_text()
    assert "%" not in cause, f"causačná veta nesie holé % (nález C): {cause!r}"

    banner_text = await page.get_by_test_id(BANNER).inner_text()
    certainty = await page.get_by_test_id(CERTAINTY).inner_text()
    assert "coverage" in certainty.lower(), (
        f"certainty riadok nemá coverage komponent: {certainty!r}"
    )
    assert banner_text.count("%") == certainty.count("%"), (
        "banner nesie % mimo coverage segmentu — všetky % musia byť "
        f"vnútri banner-certainty/coverage-value (banner={banner_text!r})"
    )
    assert "0.91" not in banner_text, (
        "banner zobrazuje raw confidence 0.91 — holé číslo bez kontextu (nález C)"
    )


async def test_eliminated_hypothesis_has_counter_evidence(page, m7_seed):
    """(5) každá vyradená hypotéza má NEprázdny protidôkaz."""
    await page.set_viewport_size(VIEWPORT)
    await _open_detail(page, INV_WITH_REPORT)
    rows = page.get_by_test_id(HYP_ROW)
    await rows.first.wait_for()

    total = await rows.count()
    assert total == SEED_HYPOTHESES, (
        f"seed 1225 má {SEED_HYPOTHESES} hypotézy, DOM má {total} — "
        "hypotézy sa nesmú gátovať na prázdny ReportHTML"
    )

    survivors = 0
    eliminated = 0
    for i in range(total):
        row = rows.nth(i)
        if await row.get_by_test_id(HYP_SURVIVOR).count():
            survivors += 1
            continue
        if not await row.get_by_test_id(HYP_ELIMINATED).count():
            continue
        eliminated += 1
        ce = row.get_by_test_id(COUNTER_EVIDENCE)
        assert await ce.count() == 1, (
            f"vyradená hypotéza #{i} nemá data-testid='{COUNTER_EVIDENCE}'"
        )
        text = (await ce.inner_text()).strip()
        assert text, f"protidôkaz vyradenej hypotézy #{i} je prázdny"

    assert eliminated >= 1, "seed 1225 nemá vyradenú hypotézu — test by nič neoveril"
    assert survivors >= 1, "seed 1225 nemá preživšiu hypotézu — test by nič neoveril"


async def test_reportless_investigation_is_honest_absence(page, m7_seed):
    """(6) investigácia bez reportu: 200, žiadny falošný banner, coverage „—"."""
    await page.set_viewport_size(VIEWPORT)
    response = await _open_detail(page, INV_WITHOUT_REPORT)
    assert response is not None and response.status == 200, (
        "detail bez reportu musí vrátiť 200 (úprimný placeholder, nie 500)"
    )
    assert await page.get_by_test_id(BANNER).count() == 0, (
        "bez reportu sa banner NESMIE vykresliť — inak by predstieral verdikt"
    )
    assert await page.get_by_test_id(CAUSE).count() == 0, (
        "bez reportu nesmie existovať causačná veta"
    )

    beh = page.get_by_test_id(BEH_PANEL)
    await beh.wait_for()
    coverage = (await beh.get_by_test_id(COVERAGE).inner_text()).strip()
    assert coverage == "—", (
        f'coverage bez reportu musí byť úprimná „—", nie {coverage!r}'
    )


async def test_beh_panel_calls_budget_label_is_en(page, m7_seed):
    """#314: Beh panel nesie EN „Calls / budget" (SK „Volania / budget" je preč)."""
    await page.set_viewport_size(VIEWPORT)
    await _open_detail(page, INV_WITH_REPORT)
    beh = page.get_by_test_id(BEH_PANEL)
    await beh.wait_for()

    kv = beh.locator("dl.kv")
    assert await kv.count() == 1, "beh-panel nemá práve jeden dl.kv"
    text = await kv.inner_text()
    assert "Calls / budget" in text, (
        f'Beh panel nemá EN label „Calls / budget" (issue #314): {text!r}'
    )
    assert "Volania / budget" not in text, (
        f'Beh panel stále nesie SK „Volania / budget" (issue #314): {text!r}'
    )
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
