"""Dashboard testy (P1, chain #127): KPI strip, sparkline, recently finished,
empty states, relatívny čas.

issue #316/UI-21: legacy T-7xx sekcie (Queue & throughput, Active P1/P2,
Recently finished) sú zbalené v jednom predvolene zatvorenom
`<details data-testid="dash-legacy-details">` (Prehľad sa musí zmestiť na
1 obrazovku). Testy, ktoré z týchto sekcií ČÍTAJÚ, ich preto najprv rozbalia
pomocou `_open_legacy_details` — asercie ostávajú nezmenené (nulové oslabenie).
"""
import re

from conftest import BASE

LEGACY_DETAILS = '[data-testid="dash-legacy-details"]'


async def _open_legacy_details(page):
    """Rozbalí zbalené legacy sekcie (#316) — čítanie vyžaduje ich render.

    Predvolene zatvorený <details> skrýva obsah (aj innerText), takže testy
    legacy sekcií by nad zatvoreným panelom merali prázdno — rozbalenie drží
    pôvodnú silu asercí (žiadne „skryté = splnené").
    """
    details = page.locator(LEGACY_DETAILS)
    assert await details.count() == 1, "chýba zbalený legacy panel #316 (dash-legacy-details)"
    if not await details.evaluate("el => el.open"):
        await details.locator("summary").click()
    await details.locator("h2", has_text="Queue & throughput").first.wait_for(state="visible")


async def test_kpi_strip_present_and_linked(page):
    """5 KPI kariet nad foldom (#301 rad 5), každá linkuje na svoj cieľ."""
    await page.goto(BASE + "/")
    # issue #301/UI-16 bod 3 zmenil obsah radu: Queue depth a Outbox karty
    # odišli, pribudli Review pending a Verdicty dnes. Kontrakt karty je
    # data-testid (nie text labelu), takže sa karty hľadajú cez testid —
    # 5 kariet a klikacia hlavička ostávajú striktne overené.
    testids = ("kpi-p1", "kpi-p2", "kpi-review", "kpi-running", "kpi-verdicts-dnes")
    for testid in testids:
        card = page.locator(f'[data-testid="{testid}-card"]')
        assert await card.count() == 1, f"KPI karta {testid} chýba alebo je duplicitná"
        href = await card.get_attribute("href")
        assert href, f"KPI karta {testid} nemá href"
        if testid == "kpi-verdicts-dnes":
            # karta verdiktov dnes skáče na sekciu prehľadu, nie na route
            assert href == "#verdikty", f"karta {testid} nemieri na #verdikty: {href}"
        else:
            assert href.startswith("/"), f"karta {testid} nemieri na route: {href}"


async def test_kpi_numbers_match_filters(page):
    """KPI P1 = pravdivý COUNT(*) segmentu; zoznam môže byť LIMITovaný stranou.

    Kontrakt (issue #310): P1 karta nesie COUNT(*) celej D1 P1 populácie aktívnych
    problémov (to isté číslo, ktoré voči DB overuje test_63), kým zoznam
    /problems je stránkovaný (default limit 50). Pôvodná asercia „počet riadkov ==
    KPI" preto platila len pre 1-riadkový seed a na M7 seede padala
    (KPI P1=10 ale filter vrátil 50, after_run.log). Test overuje INTEGRÁCIU
    karty a segmentu: po prekliku je v URL filter priority=P1 a súhrn
    „zobrazených X z N" (data-testid=problems-shown-total) nesie N == KPI;
    X je počet riadkov strany (X <= N, N > 50 ⇒ X < N). Prázdny segment (N == 0)
    tabuľku vôbec nevykreslí — overuje sa empty state, nie tabuľka.
    """
    await page.goto(BASE + "/")
    value_el = page.locator('[data-testid="kpi-p1"]')
    await value_el.wait_for()
    raw = (await value_el.inner_text()).strip()
    assert raw.lstrip("-").isdigit(), f"kpi-p1 nie je číslo: {raw!r}"
    val = int(raw)
    await page.locator('[data-testid="kpi-p1-card"]').click()
    # Filter-intent pôvodného testu: karta musí otvoriť P1 segment (priority=P1
    # je legacy alias parsera na band=P1 — guiSegmentQuery).
    assert "priority=P1" in page.url, f"preklik KPI nestratil filter do URL: {page.url}"
    summary = page.locator('[data-testid="problems-shown-total"]')
    await summary.wait_for()
    text = (await summary.inner_text()).strip()
    m = re.search(r"showing (\d+) of (\d+)", text)
    assert m, f"súhrn zoznamu nemá tvar 'showing X of N': {text!r}"
    shown, total = int(m.group(1)), int(m.group(2))
    assert total == val, (
        f"KPI P1={val}, ale segment ?priority=P1 hlási N={total} — KPI a zoznam "
        f"musia ísť z toho istého D1 predikátu"
    )
    if total == 0:
        # Prázdny segment: šablóna tabuľku nevykreslí (partials.html: Rows prázdne
        # ⇒ div.empty) — čakať na table by timeoutovalo.
        assert await page.locator('[data-testid="problems-table"]').count() == 0, (
            "prázdny segment nesmie vykresliť tabuľku"
        )
        assert "No problems match" in (await page.locator("main").inner_text()), (
            "prázdny segment nemá empty state"
        )
        return
    assert 1 <= shown <= total, f"zobrazených {shown} z {total} — mimo rozsahu strany"
    rows = page.locator('[data-testid="problem-row"]')
    assert await rows.count() == shown, (
        f"súhrn hlási zobrazených {shown}, DOM má {await rows.count()} riadkov"
    )


async def test_sparkline_rendered(page):
    """Sparkline (14 dní) má vizuálne stĺpce/segmenty a alt text."""
    await page.goto(BASE + "/")
    spark = page.locator(".sparkline")
    assert await spark.count() >= 1
    bars = spark.locator("*")
    assert await bars.count() >= 14


# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #310 fixup ISS-1: docstring cituje správne migrácie verdict domény — 000035 zavádza CHECK a 000045 ho rozširuje; 000031 je len data_limited)
async def test_recently_finished_with_verdict_chip(page):
    """Recently finished tabuľka: verdict chip + detail link.

    Chip nesie `root_cause_status` reportu (dashboard.html: text = guiDash
    .RootCauseStatus + voliteľný „(data-limited)" marker), takže doména textu je
    CHECK z migrácií 000035+000045 — PROVEN | ELIMINATED_ALL | UNRESOLVED |
    UNPROVEN | POTENTIAL_CANDIDATE, prázdny report ⇒ „—". Starý tuple
    RESOLVED/PARTIAL patril display labelom, nie report stĺpcu (issue #310 nález:
    chip ukazoval PROVEN a test padal na stale enum).
    """
    await page.goto(BASE + "/")
    await _open_legacy_details(page)
    sec = page.locator("h2:has-text('Recently finished') + table, "
                       "h2:has-text('Recently finished') ~ table").first
    first_row = sec.locator("tbody tr").first
    verdict = (await first_row.locator("td").first.inner_text()).strip()
    base = verdict.replace(" (data-limited)", "").strip()
    assert base in ("PROVEN", "ELIMINATED_ALL", "UNRESOLVED", "UNPROVEN",
                    "POTENTIAL_CANDIDATE", "—"), f"nečakaný verdict chip: {verdict!r}"
    assert await first_row.locator("a:has-text('detail')").count() == 1


async def test_empty_states_tone(page):
    """Empty state patrí LEN prázdnym sekciám (D3: žiadne klamlivé „—")."""
    await page.goto(BASE + "/")
    await _open_legacy_details(page)
    body = await page.locator("main").inner_text()
    # m7 seed má v Active P1 aj Active P2 riadky (párové počty stráži test_63)
    # → placeholder v týchto sekciách by bol klamlivý empty state.
    assert "No active P1 problems" not in body, (
        "Active P1 má riadky, ale vykreslil empty state"
    )
    assert "No active P2 problems" not in body, (
        "Active P2 má riadky, ale vykreslil empty state"
    )
    # Bežiace (#301 bod 5): v seede nič nebeží → rail nesie úprimný empty state
    # namiesto spinnera/prázdneho zoznamu; text sa overuje v sekcii railu.
    rail = page.get_by_test_id("rail-running")
    assert "Nothing is running" in (await rail.inner_text()), (
        "prázdny rail Bežiace nemá empty state „Nič nebeží (—)“"
    )


async def test_relative_time_and_title(page):
    """Časy sú relatívne (ago) a title nesie absolútny UTC."""
    await page.goto(BASE + "/")
    await _open_legacy_details(page)
    t = page.locator("main table time").first
    rel = (await t.inner_text()).strip()
    assert "ago" in rel or "now" in rel or "just" in rel
    title = await t.get_attribute("title")
    assert title and "UTC" in title


async def test_kpi_running_investigations_card_tooltip(page):
    """#172 (CR-13/B, AK-1): KPI karta 'Running investigations' nesie tooltip
    state=investigating a kliká na running sekciu."""
    await page.goto(BASE + "/")
    cards = page.locator("main a:has-text('RUNNING INVESTIGATIONS')")
    assert await cards.count() == 1
    card = cards.first
    assert (await card.get_attribute("title")) == "state=investigating"
    assert (await card.get_attribute("href")) == "/#running-investigations"


async def test_queue_cards_truthful_tooltips(page):
    """#172 (CR-13/B, AK-2 + A2 + AK-3) + #257/ER-72: 'Concurrency limit'
    tooltip vysvetľuje LLM výzvy v rámci jedného behu a strop
    GNOT_MAX_CONCURRENT (tvrdenie „behy bežia sériálne" #257 prekonané:
    súbežnosť je konfigurovateľná, tooltip nesmie klamať), 'Workers' riadok = 1
    a Backlog ETA nesie vysvetlenie, keď je hodnota '—' (arrival > throughput)."""
    await page.goto(BASE + "/")
    await _open_legacy_details(page)
    conc = page.locator("main .card-grid li", has_text="Concurrency limit").first
    title = await conc.get_attribute("title")
    assert title and "LLM" in title and "GNOT_MAX_CONCURRENT" in title

    workers = page.locator("main .card-grid li", has_text="Workers")
    assert await workers.count() == 1
    assert (await workers.first.locator("span.v").inner_text()).strip() == "1"

    eta = page.locator("main .card-grid li", has_text="Backlog ETA")
    assert await eta.count() == 1
    val = (await eta.first.locator("span.v").inner_text()).strip()
    if val == "—":
        eta_title = await eta.first.locator("span.v").get_attribute("title")
        assert eta_title and "catch up" in eta_title




# Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5

# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #310: test_kpi_numbers_match_filters — stale kontrakt „KPI == počet riadkov" nahradený integráciou karty a segmentu: karta kpi-p1-card → URL priority=P1 → súhrn problems-shown-total „zobrazených X z N", N == KPI (list je LIMITovaný stranou 50), X == počet DOM riadkov; empty-state vetva pre N == 0 (tabuľka sa nevykresľuje, overuje sa div.empty), docstring bez „seed: 1")
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #316/UI-21: legacy sekcie zbalené do <details data-testid="dash-legacy-details"> — testy čítajúce Queue/Active P1/P2/Recently finished ich najprv rozbalia cez _open_legacy_details; asercie nezmenené, žiadne oslabenie)
