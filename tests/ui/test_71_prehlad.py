"""Prehľad — 3-sekundová vrstva (issue #301 / UI-16), akceptačné kritériá.

Tento súbor stráži sedem AK #301 na `/` (verbatim poradie issue textu):
  (1) presne JEDEN `[data-testid="statusband"]` na stránke,
  (2) číselné tokeny v texte statusbandu (regex `\\d+`) ≤ 12,
  (3) `bbox.bottom` stavového pásu + KPI radu + PRVÉHO verdiktného riadku < 900,
  (4) `kpi-review` == DB COUNT(*) pending fronty revízie (GNOT_TEST_DSN),
  (5) `kpi-p1` == DB COUNT(*) P1 podľa D1 (UI-6 semantika, rovnaká ako test_63),
  (6) na prehľade NIE JE žiadny `[hx-post*="decide"]` — rozhodnutie sa robí
      výhradne vo fronte revízie, prehľad naň len odkazuje,
  (7) Enter na 3. verdiktnom riadku (`[data-row]`, existujúci app.js
      `openFocusedRow` dispatcher) → URL sa zmení na `/investigations/{id}`
      TOHO riadku (klik aj Enter vedú na vlastnú investigáciu riadku).

Selektory sú výlučne `data-testid` (kontrakt markupu, nie CSS trieda ani text).
Výnimka je jediná: `#kpi-strip` — rad KPI kariet je wrapper z issue #129 (id je
súčasťou markupu, žiadny testid nemá) a AK bod 3 meria práve jeho spodok.

D1 SQL sa ZÁMERNE nekopíruje: `D1_P1_ACTIVE_SQL` žije v test_63 a druhá kópia
CASE klasifikácie by bola druhá pravda (kultúra „jediná definícia D1").
"""

import re

from conftest import BASE, _db_scalar, db_count
from test_63_kpi_true_counts import D1_P1_ACTIVE_SQL

# NUM_RE — AK (2): číselný token = súvislý beh ASCII číslic (rovnaká definícia
# ako statusbandNumericTokenCount v internal/api/gui_data.go; „24 h" = 1 token).
NUM_RE = re.compile(r"\d+")

# REVIEW_PENDING_SQL — presne to, čo počíta review karta: PendingCount seam
# (internal/store/repo_reviewqueue.go: COUNT(*) review_queue WHERE status='pending').
REVIEW_PENDING_SQL = "SELECT count(*) FROM review_queue WHERE status = 'pending'"

# FOLD_BOUNDARY — AK (3): stred obrazovky (1920×1080 layout) musí mať pás, KPI
# rad aj prvý verdikt nad 900 px. Merané cez bounding_box() (viewport coord.).
FOLD_BOUNDARY = 900

STATUSBAND = '[data-testid="statusband"]'
KPI_ROW = "#kpi-strip"

# DURATION_RE — token „nearest expiry <n> <min|h|d>" (guiStatusbandDuration:
# < 90 min ⇒ minúty, inak hodiny, ≥ 48 h ⇒ dni).
DURATION_RE = re.compile(r"nearest expiry (\d+) (min|h|d)")

# NEAREST_EXPIRY_MIN_SQL — vzdialenosť najbližšej expirácie pending fronty v
# minútach (prázdny výsledok = žiadny pending bod s TTL).
NEAREST_EXPIRY_MIN_SQL = """
SELECT round(extract(epoch from (min(expires_at) - now())) / 60)
FROM review_queue WHERE status = 'pending' AND expires_at IS NOT NULL
"""

_UNIT_MINUTES = {"min": 1, "h": 60, "d": 24 * 60}


async def test_single_statusband(page):
    """AK (1): presne jeden stavový pás na prehľade."""
    await page.goto(BASE + "/")
    await page.locator(STATUSBAND).first.wait_for()
    n = await page.locator(STATUSBAND).count()
    assert n == 1, f"statusband sa na prehľade nachádza {n}× — AK #301 žiada presne 1"


async def test_statusband_numeric_budget(page):
    """AK (2): v texte stavového pásu je najviac 12 číselných tokenov."""
    await page.goto(BASE + "/")
    sb = page.locator(STATUSBAND).first
    await sb.wait_for()
    text = await sb.inner_text()
    nums = NUM_RE.findall(text)
    assert len(nums) <= 12, (
        f"statusband nesie {len(nums)} číselných tokenov (AK #301 max 12): "
        f"{nums} v texte {text!r}"
    )


async def test_first_screen_above_fold(page):
    """AK (3): pás + KPI rad + 1. verdiktný riadok končia nad 900 px."""
    await page.goto(BASE + "/")
    await page.locator(STATUSBAND).first.wait_for()
    await page.get_by_test_id("verdict-row").first.wait_for()

    targets = {
        "statusband": page.locator(STATUSBAND).first,
        "kpi-riadok": page.locator(KPI_ROW).first,
        "1. verdikt": page.get_by_test_id("verdict-row").first,
    }
    for name, loc in targets.items():
        box = await loc.bounding_box()
        assert box is not None, f"{name}: bounding_box() = None (element sa nevykreslil)"
        bottom = box["y"] + box["height"]
        assert bottom < FOLD_BOUNDARY, (
            f"{name} končí na {bottom:.0f} px — AK #301 bod 3 žiada < {FOLD_BOUNDARY} px"
        )


async def test_kpi_review_equals_pending_count(page, m7_seed):
    """AK (4): kpi-review == COUNT(*) pending fronty revízie (D3 parita)."""
    want = db_count(REVIEW_PENDING_SQL)
    await page.goto(BASE + "/")
    el = page.get_by_test_id("kpi-review")
    await el.wait_for()
    got = (await el.inner_text()).strip()
    assert got == str(want), (
        f"kpi-review = {got!r}, DB COUNT(*) pending = {want} — karta nesie iný "
        f"počet než fronta revízie (D3: pravdivý COUNT(*), nie ukážka)"
    )


async def test_kpi_p1_equals_d1_active_count(page, m7_seed):
    """AK (5): kpi-p1 == COUNT(*) P1 podľa D1 (rovnaká definícia ako test_63)."""
    want = db_count(D1_P1_ACTIVE_SQL)
    assert want > 10, f"seed: D1 P1 = {want}, AK issue #291 žiada > 10"

    await page.goto(BASE + "/")
    el = page.get_by_test_id("kpi-p1")
    await el.wait_for()
    got = (await el.inner_text()).strip()
    assert got == str(want), (
        f"kpi-p1 = {got!r}, DB COUNT(*) D1 P1 = {want} — cap alebo iný predikát "
        f"presiakol do KPI (D3)"
    )


async def test_no_decide_action_on_prehlad(page):
    """AK (6): prehľad neobsahuje žiadnu decide akciu (len CTA do fronty)."""
    await page.goto(BASE + "/")
    await page.locator(STATUSBAND).first.wait_for()
    n = await page.locator('[hx-post*="decide"]').count()
    assert n == 0, (
        f"prehľad obsahuje {n}× [hx-post*=\"decide\"] — AK #301 bod 5: rozhodnutie "
        f"sa z prehľadu NEROBÍ, jediný CTA je /review-queue"
    )


async def test_enter_on_third_verdict_row_opens_its_investigation(page):
    """AK (7): Enter na 3. verdiktnom riadku → URL = /investigations/{id} riadku."""
    await page.goto(BASE + "/")
    rows = page.get_by_test_id("verdict-row")
    await rows.first.wait_for()
    total = await rows.count()
    assert total >= 3, f"prehľad má {total} verdiktných riadkov, AK #301 potrebuje ≥ 3"

    row = rows.nth(2)
    rid = await row.get_attribute("data-id")
    assert rid, "3. verdiktný riadok nemá data-id (identita riadku pre Enter)"
    href = await row.get_by_test_id("verdict-row-link").get_attribute("href")
    assert href == f"/investigations/{rid}", (
        f"odkaz riadku {href!r} nemieri na vlastnú investigáciu /investigations/{rid}"
    )

    await row.focus()
    focused = await page.evaluate("document.activeElement.hasAttribute('data-row')")
    assert focused is True, "focus() neumiestnil fokus na [data-row] riadok"

    await page.keyboard.press("Enter")
    await page.wait_for_url(
        re.compile(rf"/investigations/{re.escape(rid)}$"), timeout=5000
    )
    assert page.url.rstrip("/").endswith(f"/investigations/{rid}"), (
        f"Enter na 3. riadku neotvoril jeho investigáciu: {page.url}"
    )


async def test_statusband_expiry_token_matches_db(page, m7_seed):
    """Doplnkový guard (IMPL-3a, nález na živom stacku): expiračný token nesmie klamať.

    Pri implementácii #301 sa pole `NearestExpiryIn` v produkčnej ceste neplnilo,
    takže pás VŽDY tvrdil „nearest expiry 0 min", hoci DB mala expiráciu
    +176 min (Go unit testy pole plnili ručne → dieru nevideli). Fix je v
    `guiStatusbandSignals` (api/gui_data.go) a tento test stráži živú pariu:
    hodnota tokenu musí sedieť s `MIN(expires_at) − now()`.

    Tolerancia 60 min = hranica bucketu (hodiny sa skracujú na celé hodiny);
    defekt „vždy 0 min" padá aj tak (rozdiel > 60 min), takže guard nie je mäkký
    voči regresii, len voči floor/round hranici medzi DB čítaním a renderom.
    """
    raw = _db_scalar(NEAREST_EXPIRY_MIN_SQL).strip()
    await page.goto(BASE + "/")
    text = await page.locator(STATUSBAND).first.inner_text()

    if not raw:
        assert "no TTL" in text, f'bez pending TTL má pás tvrdiť „no TTL": {text!r}'
        return

    db_minutes = float(raw)
    m = DURATION_RE.search(text)
    assert m, f'pás nemá expiračný token „nearest expiry …": {text!r}'
    n, unit = int(m.group(1)), m.group(2)
    ui_minutes = n * _UNIT_MINUTES[unit]

    if db_minutes > 0:
        assert abs(ui_minutes - db_minutes) <= 60, (
            f'token „nearest expiry {n} {unit}" = {ui_minutes} min, DB '
            f"MIN(expires_at) − now() = {db_minutes} min — pás klame o expirácii"
        )
    else:
        assert unit == "min" and n == 0, (
            f"expirácia je po termíne (DB {db_minutes} min), token musí byť 0 min: {text!r}"
        )
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
