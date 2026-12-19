"""Funnel dneška + denný tok (issue #302 / UI-17), akceptačné kritériá.

Súbor stráži AK #302 na `/` (verbatim z issue textu):
  (1) funnel je JEDNO okno — sekcia nesie `data-window="dnes"` a každá stage
      (`.stage`) tiež `data-window="dnes"` (chyba prototypu #7: miešanie
      „dnes" + „total mix" okien sa nesmie preniesť),
  (2) text funnelu neobsahuje „total" (label „total mix" sa nepoužíva),
  (3) klik na stage → URL obsahuje `time=dnes` a DNES chip je aktívny
      (`seg-chip--active`, UI-8 okno DNES),
  (4) každá stage nesie pravdivý COUNT(*) v DNES okne (kalendárny deň
      Europe/Bratislava od 00:00 — D2, NIE 24 h posuvné okno; parita s DB),
  (5) denný tok = 10 dní, hodnota dňa je v `title` (tooltip) a chýbajúci deň
      nesie „—" (úprimná absencia, D3).

Výnimka zo selektorovej konvencie (data-testid): AK #302 doslovne žiada
triedu `.stage` — test ju preto používa na stage elementy, presne ako issue
text. Všetko ostatné ide cez `data-testid` (funnel, funnel-count-<key>,
funnel-stage-<key>, flow-day-<date>, chip-time-dnes).
"""

import re

from conftest import BASE, db_count, m7_now_window_guard

FUNNEL = '[data-testid="funnel"]'
DAILY_FLOW = '[data-testid="daily-flow"]'
STAGE = ".stage"

# DNES okno (D2) ako SQL výraz — presne to, čo počíta produkcia cez
# pTimeWindowSQL: [00:00 Europe/Bratislava, now). Test počíta očakávanie tou
# istou definíciou dňa, nikdy konštantou ani 24 h posuvným oknom.
DNES_WINDOW_SQL = (
    "(date_trunc('day', now() AT TIME ZONE 'Europe/Bratislava')) "
    "AT TIME ZONE 'Europe/Bratislava'"
)

# Parita stage → tabuľka.stĺpec (rovnaké predikáty ako store dashboardFunnelSQL).
FUNNEL_STAGE_SQL = {
    "orbit": "SELECT count(*) FROM orbit_event WHERE ts >= " + DNES_WINDOW_SQL,
    "klastry": "SELECT count(*) FROM problem_cluster WHERE created_at >= " + DNES_WINDOW_SQL,
    "problemy": "SELECT count(*) FROM problem_instance WHERE first_seen >= " + DNES_WINDOW_SQL,
    "dokoncene": "SELECT count(*) FROM investigation WHERE finished_at >= " + DNES_WINDOW_SQL,
    "verdikty": "SELECT count(*) FROM report WHERE created_at >= " + DNES_WINDOW_SQL,
}


async def test_funnel_single_window_section(page):
    """AK (1): práve jedna funnel sekcia, nesie data-window="dnes"."""
    await page.goto(BASE + "/")
    funnel = page.locator(FUNNEL)
    await funnel.first.wait_for()
    assert await funnel.count() == 1, "funnel sa na prehľade nachádza viackrát (AK #302: jedno okno)"

    window = await funnel.get_attribute("data-window")
    assert window == "dnes", (
        f'funnel sekcia má data-window={window!r} — AK #302 žiada "dnes" '
        f"(funnel je JEDNO okno, nie súčet dnes + 24 h)"
    )


async def test_every_stage_carries_dnes_window(page):
    """AK (1): každý `.stage` nesie data-window="dnes" (issue text doslovne)."""
    await page.goto(BASE + "/")
    stages = page.locator(STAGE)
    await stages.first.wait_for()
    total = await stages.count()
    assert total == 5, (
        f"funnel má {total} stage — issue #302 predpisuje 5 "
        f"(orbit → klastry → problémy → dokončené → verdikty)"
    )
    for i in range(total):
        stage = stages.nth(i)
        window = await stage.get_attribute("data-window")
        label = await stage.inner_text()
        assert window == "dnes", (
            f"stage {i} ({label!r}) má data-window={window!r} — každá stage "
            f'musí niesť okno "dnes" (AK #302)'
        )


async def test_stage_window_label_is_today(page):
    """#314: viditeľný label okna stage je EN „Today" (5×) — wire data-window ostáva „dnes"."""
    await page.goto(BASE + "/")
    labels = page.locator(".stage-window")
    await labels.first.wait_for()
    n = await labels.count()
    assert n == 5, f".stage-window elementov = {n}, očakávame 5 (jeden label na stage)"
    texts = [(await labels.nth(i).inner_text()).strip() for i in range(n)]
    assert texts == ["Today"] * 5, (
        f".stage-window texty = {texts!r} — issue #314: display label je EN „Today“ "
        f'(wire atribút data-window="dnes" sa NEMENÍ)'
    )
    assert not any("dnes" in t.lower() for t in texts), (
        f".stage-window stále renderuje SK „dnes“: {texts!r}"
    )


async def test_funnel_has_no_total_label(page):
    """AK (2): text funnelu neobsahuje „total" (label „total mix" sa nepoužíva)."""
    await page.goto(BASE + "/")
    funnel = page.locator(FUNNEL)
    await funnel.first.wait_for()
    text = await funnel.inner_text()
    assert "total" not in text.lower(), (
        f'funnel text obsahuje zakázané slovo "total" (AK #302: label '
        f'"total mix" sa nepoužíva — mix je len dnešný rozpad): {text!r}'
    )


async def test_stage_click_lands_on_dnes_window(page):
    """AK (3): klik na stage → /problems?time=dnes a DNES chip je aktívny."""
    await page.goto(BASE + "/")
    stage_link = page.locator('[data-testid="funnel-stage-orbit"] a')
    await stage_link.first.wait_for()
    await stage_link.first.click()

    await page.wait_for_url(re.compile(r"/problems\?.*time=dnes"), timeout=10000)
    assert "time=dnes" in page.url, (
        f"klik na stage neotvoril DNES okno (URL = {page.url}) — AK #302 bod 3"
    )

    chip = page.get_by_test_id("chip-time-dnes")
    await chip.wait_for()
    classes = (await chip.get_attribute("class")) or ""
    assert "seg-chip--active" in classes, (
        f"DNES chip nie je aktívny po príchode z funnelu (class={classes!r}) — "
        f"AK #302: klik stage musí pristáť v okne DNES"
    )


async def test_funnel_counts_match_db(page, m7_seed):
    """AK (4): každá stage == COUNT(*) v DNES okne (D3 parita, kalendárny deň)."""
    if m7_now_window_guard():
        for stage, sql in FUNNEL_STAGE_SQL.items():
            want = db_count(sql)
            await page.goto(BASE + "/")
            el = page.get_by_test_id(f"funnel-count-{stage}")
            await el.wait_for()
            got = (await el.inner_text()).strip()
            # Midnight okno: DNES hranica sa môže pohnúť medzi DB čítaním a
            # renderom — v 23:55–00:05 sa preto porovnáva len tvar čísla.
            assert got.isdigit() or got == "—", (
                f"stage {stage} = {got!r} — v midnight okne musí byť číslo alebo „—“"
            )
        return

    for stage, sql in FUNNEL_STAGE_SQL.items():
        want = db_count(sql)
        await page.goto(BASE + "/")
        el = page.get_by_test_id(f"funnel-count-{stage}")
        await el.wait_for()
        got = (await el.inner_text()).strip()
        assert got == str(want), (
            f"stage {stage} = {got!r}, DB COUNT v DNES okne = {want} — funnel "
            f"nesie iné číslo než kalendárny deň Europe/Bratislava (D2/D3)"
        )


async def test_daily_flow_ten_days_with_titles(page):
    """AK (5): denný tok = 10 dní, hodnota v title, žiadna vymyslená nula."""
    await page.goto(BASE + "/")
    flow = page.locator(DAILY_FLOW)
    await flow.first.wait_for()

    days = flow.locator('[data-testid^="flow-day-"]')
    n = await days.count()
    assert n == 10, f"denný tok má {n} dní — issue #302 bod 4 žiada 10"

    titled = 0
    for i in range(n):
        day = days.nth(i)
        title = await day.get_attribute("title")
        assert title, f"{i}. deň denného toku nemá title (hodnota musí byť v tooltipe)"
        titled += 1
        text = await day.inner_text()
        if text.strip() == "—":
            assert "(—)" in title, (
                f"deň bez dát má text „—“ ale tooltip netvrdí absenciu: {title!r}"
            )
    assert titled == 10, "každý deň denného toku musí niesť title s hodnotou"
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
