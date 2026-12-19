"""Klávesový register (issue #290/UI-5, vlna F1 — 5/5).

Akceptačné kritériá issue #290:
  (a) `Enter` na fokusovanom tlačidle vyvolá klik tlačidla (zmení stav cieľa) a
      NEZmení URL na investigáciu — chyba prototypu K-5 (globálny Enter handler
      blokoval tlačidlá cez preventDefault).
  (b) kbdhelp sa renderuje z registra (`window.__keyRegistry`): skratka `s`
      (issue #311 — zastavenie bežiaceho behu) sa inzeruje LEN na detaile
      investigácie (screens=["investigation"]); inde sa nevykreslí (chyba K-6 =
      inzerovať akciu mimo jej obrazovky). `p` je od UI-10 implementované
      a renderuje sa len na obrazovke review. Každý riadok má handler.
  (c) `1/2/3/4` prepnú obrazovku (Prehľad · Problémy · Review · Správa).
  (d) písanie `j` do vyhľadávacieho poľa nespustí navigáciu (editable guard).

Kontext obrazovky je server-side: `<body data-screen="…">` (krok 1 issue), JS ho
len číta. kbdhelp riadky nesú `data-key`/`data-label` = kľúč a label z registra,
aby sa dala overiť väzba riadok ↔ handler bez scrapovania textu.
"""

import re

from conftest import BASE

CHEATSHEET = "#cheatsheet"
SEARCH = "input[type='search'][data-testid='search-input']"
# Seed investigácia s reportom (m7_seed sekcia 8) — obrazovka investigation pre
# per-screen kbdhelp kontrakt skratky `s` (issue #311).
INV_KEYBOARD = "00000000-0000-7000-8000-000000001225"


async def test_enter_on_button_does_not_navigate(page):
    """(a) K-5: Enter na tlačidle = natívny klik, nie row-handler ani navigácia."""
    await page.goto(BASE + "/")
    await page.wait_for_selector("footer button[data-open-cheatsheet]")

    btn = page.locator("footer button[data-open-cheatsheet]")
    await btn.focus()
    before = page.url
    await page.keyboard.press("Enter")
    await page.wait_for_timeout(300)

    opened = await page.locator(CHEATSHEET).evaluate("d => d.open")
    assert opened is True, "Enter na fokusovanom tlačidle nevyvolal klik (K-5 regresia)"
    assert "/investigations/" not in page.url, (
        f"Enter na tlačidle navigoval na investigáciu: {page.url}"
    )
    assert page.url == before, f"Enter na tlačidle zmenil URL: {before} → {page.url}"


async def test_enter_on_focused_row_opens_problem(page):
    """(a, doplnok) Enter na riadku [data-row] ostáva funkčný — otvorí detail.

    Od issue #294/UI-9 Enter otvára bočný panel vybraného riadku (P-2, fallback
    §7.3) namiesto navigácie na /problems/{id}: URL ostáva na zozname (filtre
    nestráca, dopĺňa sa len ?sel=), panel nesie data-id fokusovaného riadku.
    K-5 (Enter na tlačidle/linku nič neblokuje) overuje test vyššie.
    """
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table tbody tr[data-row]")

    await page.keyboard.press("j")  # j = fokus na 2. riadok + panel (screens problems)
    focused = await page.evaluate("document.activeElement.hasAttribute('data-row')")
    assert focused is True, "j nezfokusoval riadok [data-row]"
    focused_id = await page.evaluate("document.activeElement.getAttribute('data-id')")
    assert focused_id, "fokusovaný riadok nemá data-id"

    await page.keyboard.press("Enter")
    await page.get_by_test_id("detail-panel").wait_for(state="visible")
    await page.wait_for_function(
        """(id) => {
          const p = document.querySelector('[data-testid="detail-panel"]');
          return !!p && p.getAttribute('hidden') === null && p.getAttribute('data-id') === id;
        }""",
        arg=focused_id,
        timeout=5000,
    )
    got = await page.get_by_test_id("detail-panel").get_attribute("data-id")
    assert got == focused_id, f"Enter neotvoril panel fokusovaného riadku: panel={got} riadok={focused_id}"
    assert page.url.split("?")[0].rstrip("/").endswith("/problems"), (
        f"Enter na riadku navigoval preč zo zoznamu: {page.url}"
    )


async def test_kbdhelp_only_registered(page, m7_seed):
    """(b) D5/K-6: kbdhelp = len akcie s handlerom; `s` LEN na investigation.

    `p` (claim) je implementované od issue #295/UI-10 a je scope reviewqueue —
    na Prehľade sa nevykreslí (per-screen kbdhelp, issue #298 krok 9). `s` je od
    issue #311 implementované (zastaví bežiaci beh) a patrí VÝHRADNE obrazovke
    investigation, takže plošný ban z pôvodného K-6 sa mení na per-screen
    kontrakt: riadok existuje na detaile investigácie a NIE na Prehľade,
    Problémoch ani Review queue.
    """
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")

    registry = await page.evaluate("() => Array.isArray(window.__keyRegistry)")
    assert registry is True, "window.__keyRegistry chýba (kbdhelp nemá zdroj pravdy)"

    await page.keyboard.press("?")
    dlg = page.locator(CHEATSHEET)
    await page.wait_for_timeout(200)
    assert await dlg.evaluate("d => d.open") is True, "? neotvoril kbdhelp"

    rows = dlg.locator("tbody tr")
    n = await rows.count()
    assert n > 0, "kbdhelp nemá žiadny riadok (register sa neederoval do dialogu)"

    keys = []
    for i in range(n):
        cell = (await rows.nth(i).locator("td:first-child").inner_text()).strip().lower()
        keys.append(cell)
    assert "s" not in keys, (
        f"Prehľad inzeruje investigation-only skratku 's' (K-6); riadky={keys}"
    )

    # každý riadok má v registri handler (JS assert cez window.__keyRegistry)
    orphan = await page.evaluate(
        """() => {
          const reg = Array.isArray(window.__keyRegistry) ? window.__keyRegistry : [];
          return Array.from(document.querySelectorAll('#cheatsheet tbody tr'))
            .filter(tr => {
              const key = tr.getAttribute('data-key') || '';
              const label = tr.getAttribute('data-label') || '';
              return !reg.some(e => typeof e.handler === 'function'
                && e.key === key && e.label === label);
            })
            .map(tr => (tr.getAttribute('data-key') || '?') + '|' + (tr.getAttribute('data-label') || '?'));
        }"""
    )
    assert orphan == [], f"kbdhelp riadky bez handlera v registri: {orphan}"

    # Register: `s` smie byť PRÁVE RAZ a len so scope investigation (#311);
    # iný scope by skratku ticho rozšíril mimo jej obrazovky (K-6).
    s_entries = await page.evaluate(
        """() => (window.__keyRegistry || [])
          .filter(e => e.key === 's')
          .map(e => ({screens: e.screens || [], label: e.label || ''}))"""
    )
    assert len(s_entries) == 1, (
        f"register má {len(s_entries)} záznamov pre 's' — issue #311 žiada práve "
        f"jeden (per-screen investigation); záznamy={s_entries}"
    )
    assert s_entries[0]["screens"] == ["investigation"], (
        "'s' je registrované mimo scope investigation: "
        f"screens={s_entries[0]['screens']!r} (očakávané ['investigation'])"
    )
    assert "stop" in s_entries[0]["label"].lower(), (
        f"label skratky 's' nemá EN 'Stop…' (issue #311 AK8): {s_entries[0]['label']!r}"
    )

    # Per-screen kbdhelp: `s` LEN na detaile investigácie; inde NIE (K-6).
    # Každý goto = nový dokument, takže dialóg je zavretý a `?` ho otvorí.
    await page.goto(f"{BASE}/investigations/{INV_KEYBOARD}")
    await page.wait_for_selector("body[data-screen='investigation']")
    await page.keyboard.press("?")
    await page.wait_for_timeout(200)
    s_row = dlg.locator("tbody tr[data-key='s']")
    assert await s_row.count() == 1, (
        "detail investigácie neinzeruje skratku 's' — issue #311 ju zaviedla "
        "práve pre túto obrazovku"
    )
    s_text = await s_row.inner_text()
    assert "stop" in s_text.lower(), f"riadok 's' nemá EN label 'Stop…': {s_text!r}"

    for path, screen in (
        ("/problems", "problems"),
        ("/review-queue", "reviewqueue"),
    ):
        await page.goto(BASE + path)
        await page.wait_for_selector("body[data-screen='" + screen + "']")
        await page.keyboard.press("?")
        await page.wait_for_timeout(200)
        assert await dlg.locator("tbody tr[data-key='s']").count() == 0, (
            f"{path}: kbdhelp inzeruje investigation-only skratku 's' (K-6)"
        )


async def test_number_keys_switch_screens(page):
    """(c) 1/2/3/4 prepnú obrazovku (aktívny tab nesie aria-current)."""
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")

    steps = (
        ("2", re.compile(r"/problems$"), "nav-problemy"),
        ("3", re.compile(r"/review-queue$"), "nav-review"),
        # issue #303/UI-18: klávesa 4 mieri na /config, ktorý sa 302 presúva na
        # /sprava#config — finálny domov obrazovky Správa. Asercia (aktívny tab
        # nav-sprava) sa NEMENÍ, mení sa len cieľová URL na nové miesto.
        ("4", re.compile(r"/sprava(?:#config)?$"), "nav-sprava"),
    )
    for key, url_glob, testid in steps:
        await page.keyboard.press(key)
        await page.wait_for_url(url_glob, timeout=5000)
        current = await page.locator(f"nav a[data-testid='{testid}']").get_attribute("aria-current")
        assert current == "page", (
            f"klávesa {key}: tab {testid} nie je aktívny (aria-current={current!r}, url={page.url})"
        )
        await page.wait_for_selector("nav")

    await page.keyboard.press("1")
    await page.wait_for_url(lambda url: url.rstrip("/") == BASE.rstrip("/"), timeout=5000)
    current = await page.locator("nav a[data-testid='nav-prehlad']").get_attribute("aria-current")
    assert current == "page", f"klávesa 1: Overview nie je aktívny (url={page.url})"


async def test_typing_j_in_search_no_nav(page):
    """(d) `/` fokusuje hľadanie; písanie `j` nespustí row-navigáciu."""
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")

    box = page.locator(SEARCH)
    assert await box.count() == 1, "searchbox so data-testid='search-input' chýba"
    assert await box.is_enabled(), (
        "searchbox je disabled — `/` a písanie by netestovali reálny guard"
    )

    await page.keyboard.press("/")
    focused = await page.evaluate(
        "() => (document.activeElement.getAttribute('data-testid') || '')"
    )
    assert focused == "search-input", f"`/` nezfokusoval hľadanie (active={focused!r})"

    before = page.url
    await box.type("j")
    await page.wait_for_timeout(250)
    assert page.url == before, f"písanie 'j' do hľadania navigovalo: {before} → {page.url}"
    assert await box.input_value() == "j", "znak sa do hľadania nezapísal (prehltnutý skratkou)"


# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
# (issue #294/UI-9: test_enter_on_focused_row_opens_problem — Enter na riadku otvára
# bočný PANEL vybraného riadku (P-2 fallback §7.3), nie navigáciu /problems/{id};
# K-5 dôkaz (Enter na tlačidle nič neblokuje) ostáva v test_enter_on_button_does_not_navigate)
# Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #298/UI-13: ban list kbdhelp/registra zúžený z ("s","p") na ("s",) — `p`
# (claim) je od UI-10 implementované a per-screen kbdhelp ho na Prehľade nevykreslí,
# takže tvrdenie „p sa nikdy neukáže" už bolo nepravdivé; `s` v M7 naďalej neexistuje
# (AK #6). Test sa NEMAŽE — mení sa len rozsah zakázanej skratky a docstring.)
# Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #303/T-UI-18: krok (c) „4 → Správa" overuje cieľ na novom mieste —
# klávesa 4 mieri na /config, ktorý sa 302 presúva na /sprava#config; URL match
# je preto redirect-aware regex, asercia aria-current=page na nav-sprava
# nezmenená. Žiadne oslabenie testu, len nová adresa obrazovky.)
# Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #311: K-6 flip — plošný ban skratky `s` nahradený per-screen
# kontraktom: `s` je registrované práve raz so screens=["investigation"],
# kbdhelp riadok `s` existuje LEN na detaile investigácie (EN label "Stop…"),
# na Prehľade/Problémoch/Review queue sa neinzeruje; ostatné K-* asercie
# nedotknuté. Test sa NEMAŽE — mení sa len rozsah zakázanej skratky.)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
