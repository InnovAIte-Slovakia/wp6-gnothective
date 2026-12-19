"""Stop bežiacej investigácie — tlačidlo #inv-stop + skratka `s` (issue #311).

Prototyp v1.2 (docs/ux/prototyp-v1.2.html:626) sľubuje skratku `s` = zastaviť
bežiacu investigáciu; backend cancel API existuje
(`POST /api/v1/investigations/{id}/cancel`, internal/api/actions.go:254), ale
GUI povrch chýbal. Issue #311 dodáva GUI route + tlačidlo Stop + klávesu `s`.
Tento súbor je TDD RED dôkaz (AK7): asercie sú prvé, implementácia v ďalšom
commite; obe fázy sú popísané v MR.

Pokrytie AK #311:
  (A) na detaile BEŽIACEJ investigácie `s` → POST na GUI cancel route
      `/investigations/{id}/cancel` a stav sa naozaj zmení na `canceled`
      (overuje sa stav v DB + čip po reloade, NIE 2600 ms toast);
  (B) `s` na `/problems` = 0 POST requestov (skratka je per-screen);
  (C) `s` na UZAVRETEJ investigácii = 0 cancel requestov a `#inv-stop` tam nie
      je aktívne (disabled/skryté; disabled varianta nesie úprimný hint);
  (D) `#inv-stop` je na bežiacej investigácii prítomné a aktívne.

Setup — vlastný beh (anti-redundancia): test si zakladá VLASTNÝ riadok
investigácie s deterministickým UUID a stavom `investigating` (ne-terminálny ⇒
`manager.Cancel` ho smie zrušiť; `Cancel` pozná new|queued|investigating|
verifying|stalled). Nepoužíva sa klik na Investigate: ten by cez worker s
nedostupným LLM skončil v nedeterministickom terminálnom stave (test by
pretekal s workerom) a bez workera by sa route `/problems/{id}/investigate`
vôbec neregistrovala (404) — env kontrakt tests/ui/README.md §2 žiada worker ON.
Riadok sa v `finally` maže (`investigation_event` má ON DELETE CASCADE), takže
test po sebe neupratá a neovplyvní počty iných testov.

Seed: `m7_seed` (session fixture) garantuje klaster 1101 (FK) aj terminálnu
investigáciu 1238 (`closed` + report, m7_seed sekcia 9).

Nové UI stringy issue #311 sú ROVNO EN ("Stop investigation",
"Investigation canceled", "Stop running investigation") — asercie ich
očakávajú v EN (SK → EN sweep je issue #312, nie tento).
"""

import subprocess

from conftest import BASE, _db_scalar, _psql, _seed_dsn

# Vlastný beh (viď docstring): UUID mimo seedu, stav investigating = ne-terminál.
INV_RUNNING = "00000000-0000-7000-8000-000000003111"
# Seed klaster (m7_seed sekcia 1) — investigation_cluster_fkey je ON DELETE RESTRICT.
CLUSTER = "00000000-0000-7000-8000-000000001101"
# Seed 1238 = closed + report (m7_seed sekcia 9) — terminál pre AK2.
INV_TERMINAL = "00000000-0000-7000-8000-000000001238"

STOP = "inv-stop"
STOP_HINT = "inv-stop-hint"
CANCEL_SUFFIX = "/investigations/" + INV_RUNNING + "/cancel"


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


def _create_running_run():
    """Založí vlastný bežiaci beh (idempotentne — ON CONFLICT DO NOTHING)."""
    _db_exec(
        "INSERT INTO investigation "
        "(id, problem_cluster_id, state, attempt, started_at, agent_model, verifier_model) "
        f"VALUES ('{INV_RUNNING}', '{CLUSTER}', 'investigating', 1, now(), "
        "'ui311-test-agent', 'ui311-test-verifier') ON CONFLICT (id) DO NOTHING"
    )


def _drop_running_run():
    """Upratá vlastný beh (investigation_event sa zmaže cez ON DELETE CASCADE)."""
    _db_exec(f"DELETE FROM investigation WHERE id = '{INV_RUNNING}'")


def _state():
    """Aktuálny stav vlastného behu — DB je zdroj pravdy, nie toast."""
    return _db_scalar(f"SELECT state FROM investigation WHERE id = '{INV_RUNNING}'")


def _post_recorder(page):
    """Zbiera POST requesty (skratka musí byť vidieť v network logu)."""
    posts = []
    page.on(
        "request",
        lambda r: posts.append(f"{r.method} {r.url}") if r.method == "POST" else None,
    )
    return posts


async def test_s_stops_running_investigation(page, m7_seed):
    """AK1+AK4: `s` na bežiacej investigácii = POST cancel + stav canceled."""
    _create_running_run()
    try:
        await page.goto(f"{BASE}/investigations/{INV_RUNNING}")
        stop = page.get_by_test_id(STOP)
        # (D) tlačidlo existuje a je aktívne na bežiacej investigácii.
        await stop.wait_for(timeout=5000)
        assert await stop.is_enabled(), (
            "#inv-stop je na bežiacej investigácii disabled — Stop musí byť "
            "použiteľný práve počas behu (issue #311 AK1)"
        )
        assert _state() == "investigating", (
            f"fixture beh nemá stav investigating (DB={_state()!r}) — cancel by "
            "nemal čo meniť"
        )

        posts = _post_recorder(page)
        # (A) `s` = zastaviť bežiaci beh → práve jeden POST na GUI cancel route.
        try:
            async with page.expect_response(
                lambda r: r.request.method == "POST"
                and r.url.endswith(CANCEL_SUFFIX),
                timeout=5000,
            ) as resp_info:
                await page.keyboard.press("s")
            resp = await resp_info.value
        except Exception as exc:  # noqa: BLE001 — prekladáme na AssertionError s dôkazom
            raise AssertionError(
                f"`s` na bežiacej investigácii nespustilo POST {CANCEL_SUFFIX} "
                f"(skratka chýba v registri alebo #inv-stop nemá handler); "
                f"POST requesty: {posts}; chyba: {exc}"
            ) from exc
        assert resp.request.method == "POST", (
            f"cancel request nemá metódu POST: {resp.request.method}"
        )

        # Stav sa mení na canceled — čakáme na STAV (toast je 2600 ms transient).
        state = ""
        for _ in range(40):
            state = _state()
            if state == "canceled":
                break
            await page.wait_for_timeout(100)
        assert state == "canceled", (
            f"po POST {CANCEL_SUFFIX} je stav v DB {state!r}, očakávané "
            "'canceled' (cancel musí prejsť cez ten istý investigationActions seam)"
        )

        # UI po reloade nesie procesný stav canceled (čip state-canceled).
        # issue #319/UI-24: run metadata (invest-header) sú zbalené v <details>,
        # takže viditeľný stavový čip nesie hlavička Run panelu (beh-state);
        # tvrdenie ostáva rovnaké — práve jeden VIDITEĽNÝ čip state-canceled.
        await page.goto(f"{BASE}/investigations/{INV_RUNNING}")
        canceled_chip = page.locator('[data-testid="beh-panel"] .chip.state-canceled')
        await canceled_chip.wait_for(timeout=5000)
        assert await canceled_chip.count() == 1, (
            "detail po zrušení nezobrazuje práve jeden viditeľný čip state-canceled "
            "(hlavička Run panelu)"
        )
    finally:
        _drop_running_run()


async def test_s_on_problems_fires_no_request(page, m7_seed):
    """AK3: `s` mimo investigation obrazovky = 0 requestov (per-screen scope)."""
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table tbody tr[data-row]")

    posts = _post_recorder(page)
    await page.keyboard.press("s")
    await page.wait_for_timeout(600)
    assert posts == [], (
        "`s` na /problems vyvolalo POST requesty — skratka musí byť per-screen "
        f"(screens=['investigation']), nie globálna: {posts}"
    )


async def test_s_and_stop_inactive_on_terminal_investigation(page, m7_seed):
    """AK2: uzavretá investigácia — `s` no-op, #inv-stop disabled/skryté + hint."""
    await page.goto(f"{BASE}/investigations/{INV_TERMINAL}")
    await page.get_by_test_id("inv-stepper").wait_for(timeout=5000)

    # `s` na terminálnej investigácii nesmie poslať cancel (API by vrátilo 409).
    posts = _post_recorder(page)
    await page.keyboard.press("s")
    await page.wait_for_timeout(600)
    assert posts == [], (
        f"`s` na uzavretej investigácii poslalo cancel POST: {posts}"
    )

    stop = page.get_by_test_id(STOP)
    n = await stop.count()
    if n == 0:
        return  # skryté = honest variant AK2 (žiadna akcia, ktorá by zlyhala)
    assert n == 1, f"#inv-stop na uzavretej investigácii má {n} výskytov (očakávané 0/1)"
    assert not await stop.is_enabled(), (
        "uzavretá investigácia ponúka aktívne Stop — cancel by vrátil 409; "
        "AK2 žiada disabled/skryté"
    )
    hint = page.get_by_test_id(STOP_HINT)
    assert await hint.count() == 1, (
        "disabled #inv-stop nemá úprimný hint (data-testid='inv-stop-hint') — "
        "používateľ musí vidieť, prečo Stop nie je dostupný (AK2)"
    )
    assert (await hint.inner_text()).strip(), "hint pre disabled #inv-stop je prázdny"


# Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #311/M7-fix P1: TDD RED — asercie prvé, implementácia v ďalšom commite.
#  (A) `s` na bežiacej investigácii = POST /investigations/{id}/cancel + stav
#  canceled (DB + čip, nie toast), (B) `s` na /problems = 0 POST, (C) terminál =
#  `s` no-op + #inv-stop disabled/skryté s hintom, (D) #inv-stop aktívne počas behu.
#  Vlastný beh = deterministický fixture riadok 'investigating' s cleanupom;
#  klik na Investigate by pretekal s workerom / bez workera by route neexistovala.)
