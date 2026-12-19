"""Společné fixtures pre gnothective UI testy.

Pozn. k architektúre: všetky async fixtures sú function-scoped —
pytest-asyncio v asyncio_mode=auto používa separátne event loopy pre
session- a function-scoped fixtures a playwright async objekty zdieľané
cez loopy deadlockujú (overené 2026-09-28). Login preto cachujeme
súborom (storage_state), nie session fixture.
"""
import os
import pathlib
import shutil
import subprocess

import pytest
from playwright.async_api import async_playwright

BASE = os.environ.get("GNOT_UI_BASE", "http://localhost:8081")
KC_USER = os.environ.get("GNOT_UI_USER", "demo")
KC_PASS = os.environ.get("GNOT_UI_PASS", "demo1234")
HEADLESS = os.environ.get("GNOT_UI_HEADLESS", "1") == "1"

TMP = pathlib.Path(__file__).parent / "tmp"
STATE = TMP / "kc-state.json"


def _have_state() -> bool:
    return STATE.exists() and STATE.stat().st_size > 100


async def _login_and_save(pw):
    """Full Keycloak UI login → uloží storage_state (cookies)."""
    browser = await pw.chromium.launch(headless=HEADLESS)
    ctx = await browser.new_context()
    page = await ctx.new_page()
    try:
        await page.goto(BASE + "/")
        await page.wait_for_selector("input[name=username]", timeout=20000)
        await page.fill("input[name=username]", KC_USER)
        await page.fill("input[name=password]", KC_PASS)
        await page.click("#kc-login")
        await page.wait_for_load_state("networkidle")
        await page.wait_for_selector("details.user-menu", timeout=20000)
        TMP.mkdir(exist_ok=True)
        await ctx.storage_state(path=str(STATE))
    finally:
        await browser.close()


@pytest.fixture
async def page():
    """Prihlásená page (function-scoped, jeden event loop per test).

    - Prvý test bez cached state urobí full login a uloží cookies.
    - Ďalšie testy načítajú state; ak session medzitým expirovala
      (redirect na login), obnovia login a razí znova.
    """
    async with async_playwright() as pw:
        if not _have_state():
            await _login_and_save(pw)
        browser = await pw.chromium.launch(headless=HEADLESS)
        ctx = await browser.new_context(storage_state=str(STATE))
        page = await ctx.new_page()
        await page.goto(BASE + "/")
        if "/login" in page.url or "realms" in page.url:
            # cached session expirovala → čerstvý login
            await ctx.close()
            await browser.close()
            await _login_and_save(pw)
            browser = await pw.chromium.launch(headless=HEADLESS)
            ctx = await browser.new_context(storage_state=str(STATE))
            page = await ctx.new_page()
            await page.goto(BASE + "/")
        if "/login" in page.url or "realms" in page.url:
            await ctx.close()
            await browser.close()
            raise RuntimeError("login zlyhal ani po obnove session")
        yield page
        await ctx.close()
        await browser.close()


@pytest.fixture
async def pw():
    """Samostatný playwright handle pre testy, čo si spravia vlastný
    browser (napr. anonymný redirect test)."""
    async with async_playwright() as p:
        yield p


# ---------------------------------------------------------------------------
# M7 GUI seed (issue #287, vlna F1)
# ---------------------------------------------------------------------------
# Deterministický dataset, na ktorom sa dajú mechanicky overiť R2 pravidlá
# M7 (> 10 P1, okná 23 h / 25 h, cudzí dôkaz, unproven bez TTL). Zdroj pravdy
# je internal/api/testdata/gui_m7_seed.sql; fixtures/m7_seed.sql je jeho
# byte-identická kópia (cmp overené) — SQL sa neupravuje na jednom mieste.
#
# DSN: pytest používa GNOT_TEST_DSN, Go harness používa GNOT_TEST_DB_DSN.
# Sú zámerne oddelené — UI testy sa dajú pustiť proti scratch DB, ktorá nie je
# tá istá ako databáza Go testov (a naopak).
SEED_DSN = os.environ.get("GNOT_TEST_DSN", "")
SEED_SQL = pathlib.Path(__file__).parent / "fixtures" / "m7_seed.sql"

# D1 P-band (doslovná replika internal/store/repo_readapi.go problemListSQL):
# critical alebo rank < 0,10 → P1. Rovnaká klasifikácia ako obrazovka.
M7_P1_SQL = """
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
WHERE p.state <> 'resolved'
  AND CASE
	WHEN p.severity_median = 'critical' OR COALESCE(b.rank < 0.10, false) THEN 'P1'
	WHEN p.severity_median = 'high'     OR COALESCE(b.rank < 0.25, false) THEN 'P2'
	WHEN p.severity_median = 'medium' THEN 'P3'
	ELSE 'P4' END = 'P1'
"""


def m7_now_window_guard():
    """True v okne 23:55–00:05 Europe/Bratislava.

    Seed aj asercie počítajú "dnes" z now(); beh cez polnoc by preto flakoval.
    Testy, ktoré závisia na DNES okne, v tomto intervale preskakujú len tú
    jednu aserciu (nie celý test) — presne podľa issue #287 Riziká/pasce.
    """
    import datetime

    now = datetime.datetime.now()
    try:
        from zoneinfo import ZoneInfo

        now = datetime.datetime.now(ZoneInfo("Europe/Bratislava"))
    except Exception:  # tzdata chýba → systémový lokálny čas je najbližšia náhrada
        pass
    minutes = now.hour * 60 + now.minute
    return minutes >= 23 * 60 + 55 or minutes < 5


def _psql():
    exe = shutil.which("psql")
    if not exe:
        raise RuntimeError(
            "psql nie je v PATH — fixture m7_seed a db_count ho potrebujú. "
            "Nainštaluj libpq/postgresql (brew install postgresql) alebo nastav PATH."
        )
    return exe


def _seed_dsn():
    if not SEED_DSN:
        raise RuntimeError(
            "GNOT_TEST_DSN nie je nastavený — fixture m7_seed potrebuje DSN na "
            "Postgres so schémou, napr. "
            "postgres://postgres@localhost:5433/gnothective?sslmode=disable "
            "(Go harness používa GNOT_TEST_DB_DSN; pytest má vlastnú premennú)."
        )
    return SEED_DSN


def _db_scalar(sql):
    """Jedna skalárna hodnota cez psql (bez novej Python závislosti)."""
    proc = subprocess.run(
        [_psql(), _seed_dsn(), "-v", "ON_ERROR_STOP=1", "-tA", "-c", sql],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"psql zlyhal ({proc.returncode}): {proc.stderr.strip()}")
    return proc.stdout.strip()


def db_count(sql):
    """Počet riadkov pre AK "počet == COUNT(*)" (napr. pravdivý review počet).

    Príklad: db_count("SELECT count(*) FROM review_queue WHERE status='pending'")
    """
    return int(_db_scalar(sql))


@pytest.fixture(scope="session")
def m7_seed():
    """Aplikuje M7 seed a vráti ID kľúčových entít + počty.

    Session-scoped a idempotentný: SQL má deterministické UUID a všetky
    INSERT-y chránené ON CONFLICT DO NOTHING, takže druhé spustenie nemení
    COUNT (akceptačné kritérium issue #287). Fixture je synchrónna zámerne —
    pytest-asyncio asyncio_mode=auto drží async session fixtures v separátnom
    event loope, čo pri playwright objektoch deadlockuje (viď hlavička súboru);
    DB práca cez psql subprocess žiadny loop nepotrebuje.
    """
    if not SEED_SQL.exists():
        raise RuntimeError(f"seed SQL chýba: {SEED_SQL}")

    proc = subprocess.run(
        [_psql(), _seed_dsn(), "-v", "ON_ERROR_STOP=1", "-1", "-q", "-f", str(SEED_SQL)],
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"seed SQL zlyhal ({proc.returncode}): {proc.stderr.strip()}")

    ids = {
        # Dôkaz, ktorý patrí INEJ investigácii, než review bod, ktorý ho cituje.
        "foreign_evidence_id": _db_scalar(
            "SELECT r.contradicting_evidence_ids[1] FROM review_queue r "
            "JOIN evidence e ON e.id::text = r.contradicting_evidence_ids[1] "
            "WHERE r.kind = 'disputed_proven' AND e.investigation_id <> r.investigation_id "
            "ORDER BY r.id LIMIT 1"
        ),
        "unproven_id": _db_scalar(
            "SELECT id FROM review_queue WHERE kind = 'unproven_finding' "
            "AND status = 'pending' ORDER BY id LIMIT 1"
        ),
        "disputed_id": _db_scalar(
            "SELECT id FROM review_queue WHERE kind = 'disputed_proven' "
            "AND status = 'pending' ORDER BY expires_at, id LIMIT 1"
        ),
        "p1_problem_id": _db_scalar(
            "SELECT id FROM problem_instance WHERE state = 'active' "
            "AND severity_median = 'critical' ORDER BY id LIMIT 1"
        ),
        "stale_problem_id": _db_scalar(
            "SELECT id FROM problem_instance WHERE state = 'stale' ORDER BY id LIMIT 1"
        ),
        "resolved_problem_id": _db_scalar(
            "SELECT id FROM problem_instance WHERE state = 'resolved' ORDER BY id LIMIT 1"
        ),
    }
    missing = [k for k, v in ids.items() if not v]
    if missing:
        raise RuntimeError(f"seed neobsahuje očakávané entity: {', '.join(missing)}")

    counts = {
        "problems_active": int(_db_scalar(
            "SELECT count(*) FROM problem_instance WHERE state = 'active'")),
        "p1": int(_db_scalar(M7_P1_SQL)),
        "stale": int(_db_scalar(
            "SELECT count(*) FROM problem_instance WHERE state = 'stale'")),
        "resolved": int(_db_scalar(
            "SELECT count(*) FROM problem_instance WHERE state = 'resolved'")),
        "review_pending": int(_db_scalar(
            "SELECT count(*) FROM review_queue WHERE status = 'pending'")),
        "unproven_no_ttl": int(_db_scalar(
            "SELECT count(*) FROM review_queue WHERE kind = 'unproven_finding' "
            "AND status = 'pending' AND expires_at IS NULL")),
        "disputed": int(_db_scalar(
            "SELECT count(*) FROM review_queue WHERE kind = 'disputed_proven' "
            "AND status = 'pending'")),
    }

    return {**ids, "counts": counts}

# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #287/UI-2: m7_seed fixture + db_count + m7_now_window_guard)
