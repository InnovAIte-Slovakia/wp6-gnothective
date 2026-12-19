"""Config mute rules CRUD testy (issue #133 G1 inline-refresh).

Cyklus: create (toast + inline refresh) -> riadok sa objaví BEZ page.reload()
(HX-Trigger refreshMuteRules -> section #mute-rules-table sa obnoví z
GET /partials/mute-rules-table) -> delete (toast + inline refresh) ->
riadok zmizne BEZ page.reload().

Toto je pôvodný G1-compromise (documented workaround: overovanie stavu po
page.reload(), keďže tabuľka sa neobnovovala inline — issue gap G1) teraz
STRONGER: G1 gap je implementovaný (issue #133), test preto overuje reálny
inline-refresh behavior a nepoužíva page.reload() pred kontrolou riadku.
POST je HTMX form post (hx-post) -> očakávame status 200 (toast + HX-Trigger),
toast assertion ostáva.
"""
import uuid

from conftest import BASE

CREATE_FORM = "form:has(button:has-text('Create mute rule'))"
# Issue #320: formulár „New mute rule" je zbalený v <details> (kompaktná NOC
# Správa). Test ho otvorí klikom na <summary> — presne ten klik, ktorý by urobil
# operátor; žiadna asercia sa nemení ani neoslabuje (formulár sa ovláda rovnako).
CREATE_FOLD = "details:has(form:has(button:has-text('Create mute rule')))"
TOAST = "#toast-stack .toast"

# Toast stack musí byť PRED meraním baseline prázdny (issue #310): create toast
# žije data-toast-duration = 2600 ms (toasts.html:16, app.js TOAST_DEFAULT), takže
# ak sa baseline počíta hneď po create, toast medzitým expiruje a delete toast
# „neprekročí" baseline (audit 18.11: assert 0 > 1). Timeout 6000 ms > 2600 ms
# s rezervou na render/HX-Trigger.
TOAST_STACK_DRAIN_MS = 6000


async def _wait_toast_stack_empty(page):
    """Čaká, kým z #toast-stack zmiznú VŠETKY toasty (auto-dismiss 2600 ms)."""
    await page.wait_for_function(
        "() => document.querySelectorAll('#toast-stack .toast').length === 0",
        timeout=TOAST_STACK_DRAIN_MS,
    )


async def _open_create_form(page):
    """Otvorí zbalený <details> „New mute rule" (issue #320) pred vyplnením."""
    fold = page.locator(CREATE_FOLD).first
    if not await fold.evaluate("d => d.open"):
        await fold.locator("summary").first.click()
    await page.locator(f"{CREATE_FORM} input[name=service]").wait_for(state="visible")


def _row(svc: str) -> str:
    return f"#mute-rules-table table tbody tr:has-text('{svc}')"


async def test_mute_rule_create_and_toast(page):
    """Create mute rule -> toast 'created' + riadok sa objaví inline (bez reloadu)."""
    svc = f"ui-test-{uuid.uuid4().hex[:8]}"
    await page.goto(BASE + "/config")
    await _open_create_form(page)
    await page.locator(f"{CREATE_FORM} input[name=service]").fill(svc)
    await page.locator(f"{CREATE_FORM} input[name=ttl_hours]").fill("1")
    responses = []
    page.on("response", lambda r: responses.append(r.status)
            if "mute-rules" in r.url and r.request.method == "POST" else None)
    await page.locator(f"{CREATE_FORM} button:has-text('Create mute rule')").click()
    # HTMX form post -> 200 toast + HX-Trigger refreshMuteRules (G1)
    await page.wait_for_selector("#toast-stack .toast", state="visible", timeout=5000)
    assert 200 in responses, f"create POST neodišiel 200: {responses}"
    # G1 inline refresh: nový riadok sa objaví BEZ page.reload()
    await page.wait_for_selector(_row(svc), state="visible", timeout=5000)
    # cleanup: delete (inline refresh, bez reloadu)
    await page.locator(f"{_row(svc)} button[type=submit].btn-danger").click()
    await page.wait_for_selector("#toast-stack .toast", state="visible", timeout=5000)
    await page.wait_for_selector(_row(svc), state="hidden", timeout=5000)


async def test_mute_rule_delete_toast(page):
    """Delete mute rule -> toast + riadok zmizne inline (bez reloadu).

    Baseline sa počíta až po vyprázdnení toast stacku (issue #310): create toast
    (2600 ms) inak expiruje počas delete pollu a počet toastov sa nikdy
    neprekročí baseline. Asercie ostávajú rovnaké — nový toast + inline zmiznutie
    riadku.
    """
    svc = f"ui-test-{uuid.uuid4().hex[:8]}"
    await page.goto(BASE + "/config")
    # create
    await _open_create_form(page)
    await page.locator(f"{CREATE_FORM} input[name=service]").fill(svc)
    await page.locator(f"{CREATE_FORM} input[name=ttl_hours]").fill("1")
    await page.locator(f"{CREATE_FORM} button:has-text('Create mute rule')").click()
    await page.wait_for_selector(_row(svc), state="visible", timeout=5000)
    # Počkať na auto-dismiss create toastu — baseline musí byť reálne prázdny
    # stack, inak meranie „pred/po" porovnáva dva rôzne životné cykly toastov.
    await _wait_toast_stack_empty(page)
    toasts_before = await page.locator(TOAST).count()
    assert toasts_before == 0, f"toast stack nie je prázdny pred delete: {toasts_before}"
    # delete
    responses = []
    page.on("response", lambda r: responses.append(r.status)
            if "delete" in r.url and r.request.method == "POST" else None)
    await page.locator(f"{_row(svc)} button[type=submit].btn-danger").click()
    # HTMX form post -> 200 toast + HX-Trigger refreshMuteRules (G1); response
    # event sa dispatchne asynchrónne, preto pollujeme.
    for _ in range(50):
        if responses:
            break
        await page.wait_for_timeout(100)
    assert responses, "delete POST neodišiel"
    for _ in range(50):
        if await page.locator(TOAST).count() > toasts_before:
            break
        await page.wait_for_timeout(100)
    assert await page.locator(TOAST).count() > toasts_before, \
        "delete toast sa nezobrazil"
    # G1 inline refresh: riadok zmizne BEZ page.reload()
    await page.wait_for_selector(_row(svc), state="hidden", timeout=5000)


async def test_mute_rule_wildcard_hint(page):
    """Hint text: prázdna dimenzia = wildcard."""
    await page.goto(BASE + "/config")
    body = await page.locator("main").inner_text()
    assert "wildcard" in body.lower()


# Generated/modified by AI Kilo, used model litellm/ornith-1.5
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #310: delete-toast race — _wait_toast_stack_empty pred meraním baseline (wait_for_function na count 0, timeout 6000 ms > data-toast-duration 2600 ms), takže create toast nemôže expirovať počas delete pollu; asercie nezmenené — nový toast + inline zmiznutie riadku ostávajú)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #320/UI-25: formulár „New mute rule" je zbalený v <details> — CREATE_FOLD + _open_create_form otvorí disclosure klikom na <summary> pred vyplnením; žiadna asercia sa nemení ani neoslabuje)
