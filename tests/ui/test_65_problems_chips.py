"""Segment chipy P-band/⚑ + časové presety (issue #293/UI-8).

Akceptačné kritériá issue #293, ktoré tento súbor stráži:
  (a) 2 kliky (chip-band-P1 + chip-time-24h) ⇒ všetky riadky majú
      data-band="P1"; seed riadok now−25h v zozname CHÝBA a now−23h je
      prítomný — D2 24H je POSUVNÉ okno, nie kalendárny deň (hranicu počíta
      SQL, nie proces).
  (b) číslo chip-band-P1 == COUNT(*) D1 P1 v 24h okne (db_count) a je VÄČŠIE
      ako počet zobrazených riadkov pri limit=2 — dôkaz, že číslo nie je
      veľkosť stránky (zakázaný vzor K-8).
  (c) „VŠETKO" a „BEZ LIMITU" sú v segmentovom riadku práve raz (K-4: jediný
      všetko-chip, nielen premenovaný duplikát).
  (d) F5 (reload) zachová filtre — rovnaká URL query aj rovnaké riadky
      (hx-push-url readback, žiadny stratený segment).
  (e) issue #339: klik chipu pri EXISTUJÚCOM next-cursore (`limit=2`) je 200
      (žiadny dedený hx-vals s cursorom starého filtra ⇒ errCursorScope 400),
      riadky sú prefiltrované a URL posunutá; 15 s polling drží ZOBRAZENÚ
      stranu (wrapper hx-get nesie cursor strany, nie NextCursor ⇒ žiadny
      auto-advance o stranu každých 15 s).

Selektory sú VÝHRADNE data-testid (kontrakt markupu, nie CSS trieda ani text);
data-id/data-band sa čítajú z riadkov nájdených cez data-testid="problem-row"
(identita elementu ide cez data-testid, atribút len nesie hodnotu).

Seed: tests/ui/fixtures/m7_seed.sql — gui-m7-seed/window/23h a /25h sú
critical+active (D1 ⇒ P1 bez ohľadu na percentil), takže o ich prítomnosti
v zozname rozhoduje IBA časové okno (23h v 24h okne áno, 25h nie).
"""
import re
import subprocess

import pytest

from conftest import BASE, _psql, _seed_dsn, db_count

# Podpísaný cursor v HTML (href Next odkaz, wrapper hx-get) — base64url token.
CURSOR_RE = re.compile(r"[?&]cursor=([A-Za-z0-9_-]+)")

# Deterministické UUID seedu (sekcia "4× okno", D2).
SEED_23H = "00000000-0000-7000-8000-000000000301"  # last_seen = now − 23 h
SEED_25H = "00000000-0000-7000-8000-000000000302"  # last_seen = now − 25 h

# Re-pin D2 hranice: seed počíta časy pri VLOŽENÍ (now() − 23 h) a
# ON CONFLICT DO NOTHING ich pri ďalšom spustení neobnoví — na dlho žijúcej
# lokálnej DB by 23h riadok po hodinách vypadol z posuvného 24h okna a test by
# flakoval. UPDATE nastaví presne tie isté hodnoty ako čerstvá aplikácia seedu
# (COUNT sa nemení; mení sa iba relatívna poloha hranice, ktorú test overuje).
PIN_SQL = """
UPDATE problem_instance p
SET last_seen = v.last_seen, last_change = v.last_seen
FROM (VALUES
	('gui-m7-seed/window/23h', now() - interval '23 hours'),
	('gui-m7-seed/window/25h', now() - interval '25 hours')
) AS v(fingerprint, last_seen)
WHERE p.fingerprint = v.fingerprint
"""


@pytest.fixture(autouse=True)
def _pin_window_boundaries(m7_seed):
    """Drží 23h/25h riadky na hranici 24h okna po celý beh (viď PIN_SQL)."""
    proc = subprocess.run(
        [_psql(), _seed_dsn(), "-v", "ON_ERROR_STOP=1", "-q", "-c", PIN_SQL],
        capture_output=True,
        text=True,
        check=False,
    )
    assert proc.returncode == 0, f"re-pin D2 okien zlyhal: {proc.stderr.strip()}"
    yield

# D1 P-band — doslovná replika internal/store/repo_readapi.go (band_pop CTE +
# pBandCaseSQL), zúžená D2 24h oknom (pTimeWindowSQL, POSUVNÉ now − 24 h).
# Bez state filtra: chip počítadlo aj zoznam počítajú všetky stavy v okne
# (resolved vyraďuje až percentilová populácia, nie počítadlo).
D1_P1_24H_SQL = """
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
WHERE p.last_seen >= now() - interval '24 hours'
  AND CASE
	WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
	WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
	WHEN p.severity_median = 'medium' THEN 'P3'
	ELSE 'P4' END = 'P1'
"""


async def _rows(page):
    """[(data-id, data-band)] riadkov zoznamu (množina = data-testid="problem-row")."""
    rows = page.get_by_test_id("problem-row")
    out = []
    for i in range(await rows.count()):
        r = rows.nth(i)
        out.append((await r.get_attribute("data-id"), await r.get_attribute("data-band")))
    return out


def _next_cursor(html):
    """Podpísaný next-cursor z HTML (href Next odkazu); None = posledná strana."""
    m = CURSOR_RE.search(html)
    return m.group(1) if m else None


async def _wrapper_hx_get(page):
    """hx-get wrappera #problems-list (id je htmx target kontrakt z issue #339)."""
    return await page.evaluate(
        "() => document.querySelector('#problems-list').getAttribute('hx-get')"
    )


async def _wait_rows_all_band(page, band, timeout=15000):
    """Počká, kým htmx swap dokončí a VŠETKY riadky majú daný data-band.

    Podmienka číta len riadky nájdené cez data-testid (žiadny CSS selektor
    triedy ani text) — swap nahrádza #problems-list, takže po kliku musí
    počkať, kým je nový DOM naozaj prijatý.
    """
    await page.wait_for_function(
        """(band) => {
            const rows = [...document.querySelectorAll('[data-testid="problem-row"]')];
            return rows.length > 0 && rows.every(r => r.getAttribute('data-band') === band);
        }""",
        arg=band,
        timeout=timeout,
    )


async def _chip_number(page, testid):
    """Číslo chip počítadla: text chipu = „<label> <N>", kde N je COUNT(*)."""
    text = (await page.get_by_test_id(testid).inner_text()).strip()
    digits = [tok for tok in text.split() if tok.isdigit()]
    assert digits, f"{testid}: v chip texte nie je číslo: {text!r}"
    return int(digits[-1])


async def _click_both_chips(page):
    """(a)/(d) spoločná cesta: band P1 → 24h, s čakaním na swap aj URL."""
    await page.get_by_test_id("chip-band-P1").click()
    await _wait_rows_all_band(page, "P1")
    await page.get_by_test_id("chip-time-24h").click()
    await page.wait_for_function(
        "() => location.search.includes('band=P1') && location.search.includes('time=24h')",
        timeout=15000,
    )
    await _wait_rows_all_band(page, "P1")


async def test_band_and_time_chips_filter_rows(page, m7_seed):
    """(a) 2 kliky ⇒ všetky riadky P1; now−25h chýba, now−23h prítomný."""
    await page.goto(BASE + "/problems")
    await _click_both_chips(page)

    rows = await _rows(page)
    bands = {band for _, band in rows}
    assert bands == {"P1"}, f"po klikoch nie sú všetky riadky P1: {sorted(map(str, bands))}"

    ids = {rid for rid, _ in rows}
    assert SEED_23H in ids, (
        f"seed now−23h chýba v 24h okne — posuvné okno odrezalo riadok, ktorý "
        f"patrí do okna (ids={sorted(ids)})"
    )
    assert SEED_25H not in ids, (
        "seed now−25h je v 24h okne — 24H sa počíta ako kalendárny deň alebo "
        "bez okna, nie ako posuvných now − 24 h"
    )


async def test_chip_count_is_true_total_not_page_size(page, m7_seed):
    """(b) chip-band-P1 == COUNT(*) D1 P1 ∧ 24h a > zobrazené riadky (limit=2)."""
    want = db_count(D1_P1_24H_SQL)
    assert want > 2, f"seed: D1 P1 v 24h okne = {want}, test potrebuje > 2 (dôkaz K-8)"

    await page.goto(BASE + "/problems?band=P1&time=24h&limit=2")
    await _wait_rows_all_band(page, "P1")
    rows = await _rows(page)
    assert len(rows) == 2, f"limit=2 zobrazil {len(rows)} riadkov — stránkovanie sa zmenilo"

    got = await _chip_number(page, "chip-band-P1")
    assert got == want, (
        f"chip-band-P1 = {got}, DB COUNT(*) D1 P1 ∧ 24h = {want} — číslo chipu "
        f"nie je pravdivý count (K-8) alebo sa predikát okna líši od zoznamu"
    )
    assert got > len(rows), (
        f"chip číslo {got} nie je > počet zobrazených riadkov {len(rows)} — "
        f"do počtu presiakol LIMIT stránky (K-8)"
    )

    summary = (await page.get_by_test_id("problems-shown-total").inner_text()).strip()
    assert f"of {want}" in summary, f"„zobrazených X z N“ neuvádza N={want}: {summary!r}"


async def test_single_all_and_no_limit_chips(page, m7_seed):
    """(c) „VŠETKO" a „BEZ LIMITU" práve raz (K-4 jediný všetko-chip)."""
    await page.goto(BASE + "/problems")

    assert await page.get_by_test_id("chip-all").count() == 1, "ALL chip nie je práve raz"
    assert await page.get_by_test_id("chip-time-all").count() == 1, (
        "BEZ LIMITU chip nie je práve raz"
    )

    all_text = (await page.get_by_test_id("chip-all").inner_text()).strip()
    assert all_text.startswith("ALL"), f"chip-all text = {all_text!r}, want „ALL <N>“"
    tla_text = (await page.get_by_test_id("chip-time-all").inner_text()).strip()
    assert "No limit" in tla_text, f"chip-time-all text = {tla_text!r}, want „No limit“"


async def test_reload_preserves_filters(page, m7_seed):
    """(d) F5 zachová filtre — rovnaká URL query aj rovnaké riadky."""
    await page.goto(BASE + "/problems")
    await _click_both_chips(page)

    before_url = page.url
    before = await _rows(page)
    assert before, "pred reloadom nie sú žiadne riadky"

    await page.reload()
    await page.get_by_test_id("problem-row").first.wait_for()
    await _wait_rows_all_band(page, "P1")
    after_url = page.url
    after = await _rows(page)

    assert after_url == before_url, (
        f"F5 zmenil URL: {before_url!r} → {after_url!r} — filtre sa nekódujú do URL"
    )
    assert after == before, (
        "F5 vrátil iné riadky (poradie alebo množina) — URL readback nie je "
        "ekvivalentný pôvodnému filtru"
    )


async def test_chip_click_with_next_cursor_stays_200(page, m7_seed):
    """(e) issue #339 AC1: klik chipu pri existujúcom next-cursore (limit=2).

    Pred fixom wrapper #problems-list niesol hx-vals cursor pre 15 s polling;
    htmx 2 ho dedil do chip kliku ⇒ cursor podpísaný pre starý filter ⇒ 400
    errCursorScope ⇒ tichý no-op. Po fixe chip klik nemá cursor (prvá strana
    nového výberu) a wrapperov vlastný hx-get nesie nový filter.
    """
    statuses = []

    def _track(response):
        if "/partials/problems" in response.url:
            statuses.append(response.status)

    page.on("response", _track)

    await page.goto(BASE + "/problems?limit=2")
    await page.get_by_test_id("problem-row").first.wait_for()
    assert _next_cursor(await page.content()), (
        "seed: /problems?limit=2 nemá next-cursor — test by neediloval dedenie "
        "hx-vals (podmienka original bugu)"
    )

    statuses.clear()
    await page.get_by_test_id("chip-band-P1").click()
    await _wait_rows_all_band(page, "P1")
    await page.wait_for_function(
        "() => location.search.includes('band=P1')", timeout=15000
    )

    assert statuses and all(s == 200 for s in statuses), (
        f"chip klik pri next-cursore vrátil statusy {statuses} — cursor starého "
        f"filtra sa stále dedí do hx-get (errCursorScope 400 = tichý no-op)"
    )
    assert "cursor=" not in page.url, (
        f"chip klik nezresetoval stránkovanie (cursor v URL): {page.url!r}"
    )
    assert await page.get_by_role("alert").count() == 0, (
        "po chip kliku je na stránke error banner (Invalid query)"
    )
    hx_get = await _wrapper_hx_get(page)
    assert "cursor=" not in hx_get, (
        f"po chip kliku wrapper hx-get nesie cursor ({hx_get!r}) — každý ďalší "
        f"15 s poll by 400-koval na neplatný cursor"
    )


async def test_poll_keeps_displayed_page(page, m7_seed):
    """(e) issue #339 AC3: 15 s polling nezmení zobrazenú stranu.

    Na strane 2 (limit=2 + cursor) musí wrapper hx-get niesť cursor ZOBRAZENEJ
    strany — pred fixom hx-vals posielal NextCursor (koniec strany), takže
    každý poll vrátil ďalšiu stranu (auto-advance pri total > limit).
    """
    statuses = []

    def _track(response):
        if "/partials/problems" in response.url:
            statuses.append(response.status)

    page.on("response", _track)

    await page.goto(BASE + "/problems?limit=2")
    await page.get_by_test_id("problem-row").first.wait_for()
    cursor = _next_cursor(await page.content())
    assert cursor, "seed: /problems?limit=2 nemá next-cursor"

    await page.goto(BASE + "/problems?limit=2&cursor=" + cursor)
    await page.get_by_test_id("problem-row").first.wait_for()
    before = await _rows(page)
    assert len(before) == 2, f"strana 2 nemá limit=2 riadky: {before}"

    hx_get = await _wrapper_hx_get(page)
    assert "cursor=" + cursor in hx_get, (
        f"wrapper hx-get {hx_get!r} nenesie cursor zobrazenej strany — poll by "
        f"posielal NextCursor (auto-advance o stranu)"
    )

    # Jeden skutočný 15 s poll cyklus (htmx every 15s) — počkáme na odpoveď.
    async with page.expect_response(
        lambda r: "/partials/problems" in r.url, timeout=25000
    ):
        await page.wait_for_timeout(16000)

    after = await _rows(page)
    assert after == before, (
        f"15 s poll zmenil zobrazenú stranu (auto-advance): {before} → {after}"
    )
    assert statuses and all(s == 200 for s in statuses), (
        f"poll /partials/problems vrátil statusy {statuses}, očakávame 200"
    )
    assert "cursor=" + cursor in (await _wrapper_hx_get(page)), (
        "po swape wrapper nenesie pôvodný cursor strany — ďalší poll by sa posunul"
    )



# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
