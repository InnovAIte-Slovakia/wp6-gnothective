"""Správa — konsolidovaná obrazovka (issue #303 / UI-18), akceptačné kritériá.

Súbor stráži AK #303 proti živému stacku:
  (1) legacy GET obrazovky sa presúvajú 302 → `/sprava#<sekcia>` a cieľ sa
      naozaj vykreslí: `/admin` → `#admin`, `/config` → `#config`,
      `/quality` → `#kvalita`. Overuje sa CELÝ reťazec (302 + Location hlavička
      + finálny 200 + fragment v URL + prítomnosť sekcie), nie len konečná URL —
      fragment sa na server neposiela, takže bez Location by test nič nedokázal.
  (2) query parametre starých obrazoviek prežijú redirect (`?days=7` →
      `/sprava?days=7#admin`) — inak by sa stav, ktorý stará obrazovka poznala,
      ticho zahodil.
  (3) kalibrácia: štyri počty rozhodnutí reviewera == COUNT(*) nad
      `investigation_feedback` podľa `evidence->0->>'action'` (R3 PRIMARY,
      rovnaký predikát ako `store.FeedbackActionCounts`) a pending == pravdivý
      COUNT(*) fronty revízie (D3). Fixture vkladá deterministické feedback
      riadky (vrátane šumu: preklep v akcii, prázdny objekt, formulár bez
      akcie) a po teste ich maže — parita je preto netriviálna, nie 0 == 0.
  (4) poradie sekcií je záväzné (issue #303 krok 1): #outbox · #kalibrácia ·
      #kvalita · #config · #admin (merané poradím v DOM).
  (5) nav tab „Správa" mieri na `/sprava` a po príchode nesie aria-current.
  (6) diagnostická nota „30–60 %" je viditeľná v sekcii kalibrácie ako
      diagnostická metrika, NIE target (issue #303 krok 3).
  (7) rola viewer: sekcie #kalibrácia a #kvalita sú v DOM, `#admin` (ani
      `#config`) v DOM NIE JE — dáta sa nižšej role nenačítajú, nielen skryjú;
      legacy `/admin` zostáva na pôvodnej úrovni ⇒ viewer dostane 403
      (presun obrazovky nesmie rozšíriť práva).

Viewer fixture: dev Keycloak nemá v demo sadzbe používateľa s rolou viewer,
preto test používa credentials z `GNOT_UI_VIEWER_USER`/`GNOT_UI_VIEWER_PASS`
(provisioning je env záležitosť stacku, nie repo fixture). Keď premenné nie sú
nastavené, viewer test sa PRESKOČÍ s explicitným odkazom na Go pokrytie
(`TestSpravaSectionsRoleMatrix`) — žiadna predstieraná asercia (NO faking).

Selektory: `data-testid` (kontrakt markupu). Výnimka je jediná: fragment `#admin`
v URL, ktorý issue #303 doslovne predpisuje.
"""

import os
import subprocess

import pytest

from conftest import BASE, HEADLESS, _db_scalar, _psql, _seed_dsn, db_count

# Sekcie v issue-poradí (issue #303 krok 1) — testid + fragment kotvy.
SECTIONS = (
    ("outbox", "sprava-outbox"),
    ("kalibracia", "sprava-kalibracia"),
    ("kvalita", "sprava-kvalita"),
    ("config", "sprava-config"),
    ("admin", "sprava-admin"),
)

# Legacy routa → (fragment, testid sekcie) podľa issue #303 kroku 2.
LEGACY = {
    "/admin": ("admin", "sprava-admin"),
    "/config": ("config", "sprava-config"),
    "/quality": ("kvalita", "sprava-kvalita"),
}

# Parita kalibrácie: presne predikát store.FeedbackActionCounts
# (count(*) FILTER (WHERE evidence->0->>'action' = '<ReviewAction*>'), WHERE
# action IS NOT NULL) — druhá definícia by bola druhá pravda.
CALIB_SQL = {
    "kalibracia-confirmed": "confirm_proven",
    "kalibracia-downgraded": "downgrade_unresolved",
    "kalibracia-reinvestigated": "reinvestigate",
    "kalibracia-closed": "close_as_finding",
}

REVIEW_PENDING_SQL = "SELECT count(*) FROM review_queue WHERE status = 'pending'"

# created_by značka fixture riadkov — podľa nej sa robí cleanup; hodnota nie je
# doménová, takže nemôže zasiahnuť produkčné dáta.
FIXTURE_ACTOR = "ui18-test"


def _db_exec(sql):
    """Spustí SQL bez skalárneho výstupu (fixture insert/cleanup)."""
    proc = subprocess.run(
        [_psql(), _seed_dsn(), "-v", "ON_ERROR_STOP=1", "-q", "-c", sql],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"psql zlyhal ({proc.returncode}): {proc.stderr.strip()}")


def _insert_feedback_fixture():
    """Vloží feedback riadky s RÔZNYMI akciami + šum, ktorý sa počítať nesmie."""
    inv = _db_scalar("SELECT id FROM investigation ORDER BY id LIMIT 1")
    if not inv:
        raise RuntimeError("DB nemá žiadnu investigáciu — nemožno vložiť feedback fixture")

    rows = [
        # (rating, evidence jsonb, poznámka)
        ("confirmed", """[{"action":"confirm_proven"}]""", "fixture confirm 1"),
        ("confirmed", """[{"action":"confirm_proven"}]""", "fixture confirm 2"),
        ("incorrect", """[{"action":"downgrade_unresolved"}]""", "fixture downgrade"),
        ("partial", """[{"action":"reinvestigate"}]""", "fixture reinvestigate"),
        ("confirmed", """[{"action":"close_as_finding"}]""", "fixture close"),
        # Šum — nesmie sa počítať ani do jednej karty:
        ("confirmed", """[{"action":"confirm_proven_typo"}]""", "fixture typo"),
        ("confirmed", """{}""", "fixture prázdny objekt (DEFAULT evidence)"),
        ("confirmed", """[{"review_queue_id":"x"}]""", "fixture formulár bez akcie"),
    ]
    values = ",\n".join(
        f"(gen_random_uuid(), '{inv}', '{rating}', '{FIXTURE_ACTOR}', "
        f"'{note}', '{evidence}'::jsonb)"
        for rating, evidence, note in rows
    )
    _db_exec(
        "INSERT INTO investigation_feedback "
        "(id, investigation_id, rating, created_by, note, evidence) VALUES " + values
    )


def _cleanup_feedback_fixture():
    _db_exec(
        f"DELETE FROM investigation_feedback WHERE created_by = '{FIXTURE_ACTOR}'"
    )


async def _redirect_chain(page, path):
    """Vráti chronologický reťazec hopov (status, url, Location) pre `path`."""
    resp = await page.goto(BASE + path)
    assert resp is not None, f"goto {path}: žiadna response"

    hops = []
    r = resp
    while r is not None:
        req = r.request
        location = None
        if r.status in (301, 302, 303, 307, 308):
            location = await r.header_value("location")
        hops.append({"status": r.status, "url": req.url, "location": location})
        prev = req.redirected_from
        r = await prev.response() if prev is not None else None
    hops.reverse()
    return hops


@pytest.mark.parametrize("path", sorted(LEGACY))
async def test_legacy_screen_redirects_to_sprava_section(page, path):
    """AK (1): legacy GET → 302 /sprava#<sekcia> → 200 + sekcia v DOM."""
    fragment, testid = LEGACY[path]
    hops = await _redirect_chain(page, path)

    assert len(hops) >= 2, f"{path}: reťazec bez redirectu — hoppy: {hops}"
    assert hops[0]["status"] == 302, (
        f"{path}: prvý hop {hops[0]['status']} — issue #303 krok 2 žiada 302"
    )
    assert hops[0]["location"] == f"/sprava#{fragment}", (
        f"{path}: Location = {hops[0]['location']!r}, očakávané /sprava#{fragment} "
        f"(bookmarky starých obrazoviek musia pristáť na svojej sekcii)"
    )
    assert hops[-1]["status"] == 200, (
        f"{path}: cieľ /sprava#{fragment} vrátil {hops[-1]['status']}"
    )
    assert page.url == f"{BASE}/sprava#{fragment}", (
        f"{path}: finálna URL = {page.url!r}, očakávané {BASE}/sprava#{fragment}"
    )

    section = page.get_by_test_id(testid)
    await section.wait_for()
    assert await section.is_visible(), f"{path}: sekcia {testid} sa nevykreslila"


async def test_legacy_query_params_survive_redirect(page):
    """AK (2): ?days= prežije redirect PRED fragmentom (nestratí stav obrazovky)."""
    hops = await _redirect_chain(page, "/admin?days=7")

    assert hops[0]["status"] == 302, f"/admin?days=7: prvý hop {hops[0]['status']}"
    assert hops[0]["location"] == "/sprava?days=7#admin", (
        f"redirect zahodil query: Location = {hops[0]['location']!r}, "
        f"očakávané /sprava?days=7#admin (issue #303: query pred fragmentom)"
    )
    assert "days=7" in page.url, f"query sa do cieľa nedostal: {page.url}"


async def test_kalibracia_counts_match_db(page, m7_seed):
    """AK (3): štyri karty == COUNT(*) podľa akcie v investigation_feedback."""
    _insert_feedback_fixture()
    try:
        await page.goto(BASE + "/sprava")
        await page.get_by_test_id("sprava-kalibracia").wait_for()

        for testid, action in CALIB_SQL.items():
            want = db_count(
                "SELECT count(*) FROM investigation_feedback "
                f"WHERE evidence->0->>'action' = '{action}'"
            )
            el = page.get_by_test_id(testid)
            await el.wait_for()
            got = (await el.inner_text()).strip()
            assert got == str(want), (
                f"{testid} = {got!r}, DB COUNT(*) action={action} = {want} — "
                f"karta nesie iné číslo než investigation_feedback (R3 PRIMARY; "
                f"šumové riadky s preklepom/prázdnym evidence sa nesmú počítať)"
            )
    finally:
        _cleanup_feedback_fixture()


async def test_kalibracia_pending_matches_nav_and_db(page, m7_seed):
    """AK (3): pending == COUNT(*) fronty revízie == nav badge (jeden COUNT(*))."""
    want = db_count(REVIEW_PENDING_SQL)

    await page.goto(BASE + "/sprava")
    pending = page.get_by_test_id("kalibracia-pending")
    await pending.wait_for()
    got = (await pending.inner_text()).strip()
    assert got == str(want), (
        f"kalibracia-pending = {got!r}, DB COUNT(*) pending = {want} — pending "
        f"sa neodvodzuje z dĺžky zoznamu (D3)"
    )

    badge = page.locator("[data-testid='nav-review-count']")
    if await badge.count():
        nav = (await badge.inner_text()).strip()
        assert nav == got, (
            f"kalibrácia pending {got!r} != nav badge {nav!r} — obe musia ísť "
            f"z toho istého guiNavCounts (jeden COUNT(*) na request)"
        )


async def test_sprava_sections_in_issue_order(page):
    """AK (4): admin vidí všetkých päť sekcií v issue-poradí (top→bottom)."""
    await page.goto(BASE + "/sprava")
    await page.get_by_test_id("sprava-outbox").wait_for()

    tops = []
    for _, testid in SECTIONS:
        section = page.get_by_test_id(testid)
        assert await section.count() == 1, f"sekcia {testid} chýba (admin má vidieť všetky)"
        box = await section.bounding_box()
        assert box is not None, f"sekcia {testid}: bounding_box() = None"
        tops.append((testid, box["y"]))

    ordered = [t for t, _ in sorted(tops, key=lambda x: x[1])]
    assert ordered == [t for _, t in SECTIONS], (
        f"poradie sekcií = {ordered}, issue #303 krok 1 predpisuje "
        f"{[t for _, t in SECTIONS]}"
    )

    # issue #314: kvalita nesie EN „Scope" (th aj label formulára), žiadne „Rozsah".
    kvalita = await page.get_by_test_id("sprava-kvalita").inner_text()
    assert "Scope" in kvalita, (
        f'sprava-kvalita nemá EN label „Scope" (issue #314): {kvalita!r}'
    )
    assert "Rozsah" not in kvalita, (
        f'sprava-kvalita stále nesie SK „Rozsah" (issue #314): {kvalita!r}'
    )


async def test_nav_sprava_tab_opens_sprava(page):
    """AK (5): nav tab „Správa" vedie na /sprava a nesie aria-current."""
    await page.goto(BASE + "/")
    tab = page.get_by_test_id("nav-sprava")
    await tab.wait_for()

    assert await tab.get_attribute("href") == "/sprava", (
        f"nav tab Správa mieri na {await tab.get_attribute('href')!r} — "
        f"issue #303: /sprava je jediný vstup"
    )
    await tab.click()
    await page.wait_for_url("**/sprava")
    await page.get_by_test_id("sprava-kalibracia").wait_for()

    assert await tab.get_attribute("aria-current") == "page", (
        "po príchode na /sprava tab nenesie aria-current=page (aktívny stav navigácie)"
    )


async def test_kalibracia_diagnostic_note_visible(page):
    """AK (6): nota „30–60 %" je viditeľná a označená ako diagnostika, nie target."""
    await page.goto(BASE + "/sprava")
    note = page.get_by_test_id("kalibracia-note")
    await note.wait_for()

    text = await note.inner_text()
    assert "30–60 %" in text, f'nota neobsahuje pás „30–60 %": {text!r}'
    low = text.lower()
    assert "diagnostic" in low, f'nota neoznačuje pás ako diagnostiku: {text!r}'
    assert "not a target" in low, f'nota netvrdí, že pás NIE JE target: {text!r}'


async def _login_as(pw, user, password):
    """Prihlási daného používateľa do GUI (vlastný browser, žiadny cache)."""
    browser = await pw.chromium.launch(headless=HEADLESS)
    ctx = await browser.new_context()
    page = await ctx.new_page()
    await page.goto(BASE + "/")
    await page.wait_for_selector("input[name=username]", timeout=20000)
    await page.fill("input[name=username]", user)
    await page.fill("input[name=password]", password)
    await page.click("#kc-login")
    await page.wait_for_load_state("networkidle")
    await page.wait_for_selector("details.user-menu", timeout=20000)
    return browser, ctx, page


async def test_viewer_sees_no_admin_or_config_section(pw):
    """AK (7): viewer má #kalibrácia/#kvalita, #admin ani #config nie je v DOM."""
    user = os.environ.get("GNOT_UI_VIEWER_USER", "")
    password = os.environ.get("GNOT_UI_VIEWER_PASS", "")
    if not user or not password:
        pytest.skip(
            "GNOT_UI_VIEWER_USER/GNOT_UI_VIEWER_PASS nie sú nastavené — dev KC nemá "
            "viewer používateľa v demo sade. Rolu viewer na /sprava pokrýva Go "
            "TestSpravaSectionsRoleMatrix (gui_screens_s5_test.go); test zámerne "
            "nepredstiera viewer session (NO faking)."
        )

    browser, ctx, page = await _login_as(pw, user, password)
    try:
        await page.goto(BASE + "/sprava")
        await page.get_by_test_id("sprava-kalibracia").wait_for()

        for testid in ("sprava-kalibracia", "sprava-kvalita"):
            assert await page.get_by_test_id(testid).count() == 1, (
                f"viewer nemá sekciu {testid} — viewer+ musí vidieť kalibráciu aj kvalitu"
            )
        for testid in ("sprava-outbox", "sprava-config", "sprava-admin"):
            assert await page.get_by_test_id(testid).count() == 0, (
                f"sekcia {testid} je v DOM pre rolu viewer — dáta sa nižšej role "
                f"nesmú ani načítať (issue #303 role gating)"
            )
        assert await page.locator("#admin").count() == 0, (
            "#admin je v DOM pre rolu viewer (kotva sa nesmie vykresliť)"
        )

        # Presun obrazovky nesmie rozšíriť práva: legacy /admin ostáva admin-only.
        resp = await page.goto(BASE + "/admin")
        assert resp is not None
        assert resp.status == 403, (
            f"viewer na legacy /admin dostal {resp.status} — issue #303: guard "
            f"ostáva na PÔVODNEJ úrovni (admin), 403 required_role"
        )
    finally:
        await ctx.close()
        await browser.close()
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
