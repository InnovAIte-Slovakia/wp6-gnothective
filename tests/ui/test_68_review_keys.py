"""Review klávesy (issue #298/UI-13, vlna F3).

Akceptačné kritériá issue #298 (verbatim) a ich pokrytie:
  (1) „`j`,`⇧+d` → `POST /review-queue/<id druhej položky>/decide`
      (network log), next card has different `data-id`" —
      test_j_then_shift_d_decides_second_item.
  (2) „`⇧+a` unproven 1×→0 requests, 2×→1 request `confirm_step=2`" —
      test_shift_a_unproven_requires_two_steps (TDD test menovaný v issue).
  (3) „`z` on Prehľade/Problémoch → 0 requests 0 toasts, `z` in review ≤5s
      → item back, `pending`+1" — test_z_outside_review_is_inert +
      test_z_undoes_decision_within_five_seconds.
  (4) „`a` unshifted → 0 requests" — test_unshifted_a_sends_no_request
      (toast s upozornením je povolený a overuje sa).
  (5) `p` claim + toast, kbdhelp per obrazovka (bonus, krok 9 issue) —
      test_p_claims_current_item_with_toast + test_kbdhelp_is_screen_scoped
      (review ukáže z/p/⇧+a…, Prehľad `z` neinzeruje).

Selektory sú VÝHRADNE data-testid / data-* (kebab-case). Poradie fronty je
serverové (D4: priorita ASC, expires_at ASC NULLS LAST, created_at ASC) —
test si preto „druhú položku" NIKDY nehradí konštantou: prečíta poradie
z DOM (`data-id` riadkov) a kartu kandidáta overí cez serverový `?item=`
fragment (má Downgrade / 2-krokové potvrdenie?). Očakávané počty idú z DB
(`db_count`), nikdy z konštánt.

Čistenie stavu: každé rozhodnutie test vráti cez `/undo` (okno 5 s, ten istý
actor), takže pending počet aj D4 poradie ostávajú pre ďalšie testy stabilné;
claim (`p`) je pre toho istého editora idempotentný a bod necháva pending.
"""

import re

from conftest import BASE, db_count

ROW_SEL = '[data-testid="review-queue-row"]'
CARD_SEL = '[data-testid="review-focus-card"]'
PENDING_TOTAL = "review-pending-total"
TWO_STEP_HINT = "review-two-step-hint"
KBDHELP = "kbdhelp-dialog"
TOAST_SEL = "#toast-stack [data-toast-type]"

# Markery v SERVEROVOM fragmente karty (?item=) — určujú, ktoré akcie karta
# ponúka. Sú to data-* hooky šablóny, nie triedy/text.
DOWNGRADE_MARKER = 'data-testid="review-action-downgrade"'
TWO_STEP_MARKER = 'data-review-two-step="1"'

PENDING_SQL = "SELECT count(*) FROM review_queue WHERE status = 'pending'"

HX = {"HX-Request": "true"}
DECIDE_RE = re.compile(r"/review-queue/([0-9a-f-]{8,})/(decide|undo|claim)$")


class Requests:
    """Zberateľ sieťových požiadaviek stránky pre AC „0 requests" guards.

    Pripojí sa až po ustálení stránky (statika/favicon po load-e), aby nulové
    guardy nemali falošné poplašné signály z načítania dokumentu.
    """

    def __init__(self, page):
        self.items = []
        page.on("request", self._on)

    def _on(self, req):
        self.items.append(req)

    def clear(self):
        del self.items[:]

    def all(self):
        return list(self.items)

    def review_posts(self, action=None, item_id=None):
        out = []
        for req in self.items:
            if req.method != "POST":
                continue
            m = DECIDE_RE.search(req.url.split("?")[0])
            if not m:
                continue
            if action and m.group(2) != action:
                continue
            if item_id and m.group(1) != item_id:
                continue
            out.append(req)
        return out

    def dump(self):
        return [f"{r.method} {r.url}" for r in self.items]


async def _recorder(page):
    await page.wait_for_timeout(200)  # dobeh statiky po load-e (žiadne falošné requesty)
    return Requests(page)


async def _row_ids(page):
    return await page.locator(ROW_SEL).evaluate_all(
        "rows => rows.map(r => r.getAttribute('data-id') || '')"
    )


async def _open_queue(page):
    await page.goto(BASE + "/review-queue")
    await page.get_by_test_id("review-queue-row").first.wait_for()
    await page.locator(CARD_SEL).wait_for()


async def _open_card(page, item_id):
    await page.goto(BASE + "/review-queue?item=" + item_id)
    await page.wait_for_function(
        "([sel, id]) => { const c = document.querySelector(sel);"
        " return !!c && c.getAttribute('data-id') === id; }",
        arg=[CARD_SEL, item_id],
        timeout=10000,
    )


async def _card_id(page):
    return await page.locator(CARD_SEL).get_attribute("data-id")


async def _wait_card(page, item_id):
    await page.wait_for_function(
        "([sel, id]) => { const c = document.querySelector(sel);"
        " return !!c && c.getAttribute('data-id') === id; }",
        arg=[CARD_SEL, item_id],
        timeout=10000,
    )


async def _wait_card_change(page, before):
    await page.wait_for_function(
        "([sel, prev]) => { const c = document.querySelector(sel);"
        " return !!c && (c.getAttribute('data-id') || '') !== prev; }",
        arg=[CARD_SEL, before],
        timeout=10000,
    )


async def _first_row_with(page, ids, marker, from_index=0, limit=8):
    """Index prvého riadku (od from_index, max limit), ktorého karta nesie marker."""
    stop = min(len(ids), from_index + limit)
    for i in range(from_index, stop):
        resp = await page.request.get(
            BASE + "/review-queue?item=" + ids[i], headers=HX
        )
        if resp.status != 200:
            continue
        if marker in (await resp.text()):
            return i
    return -1


async def _toasts(page):
    return [(t or "").strip() for t in await page.locator(TOAST_SEL).all_text_contents()]


async def _pending_header(page):
    text = await page.get_by_test_id(PENDING_TOTAL).inner_text()
    found = re.findall(r"\d+", text)
    assert found, f"hlavička pending nemá číslo: {text!r}"
    return int(found[-1])


async def _undo(page, item_id):
    """Vráti rozhodnutie do pending (okno 5 s, ten istý actor) — čistenie stavu."""
    resp = await page.request.post(
        BASE + "/review-queue/" + item_id + "/undo", form={}, headers=HX
    )
    assert resp.status == 200, (
        f"undo po teste nevrátilo 200 (status {resp.status}): {await resp.text()}"
    )


async def test_j_then_shift_d_decides_second_item(page, m7_seed):
    """(1) j → karta druhej položky; ⇧+d ⇒ práve 1 POST decide(action=downgrade) na jej id.

    „Druhá položka" = bod, na ktorý sa kurzor posunul klávesou j (poradie drží
    server v D4); test si ju vyberie z DOM poradia, nie konštantou, a kartu
    kandidáta overí cez ?item= fragment (musí ponúkať Downgrade).
    """
    pending_before = db_count(PENDING_SQL)
    await _open_queue(page)

    ids = await _row_ids(page)
    assert len(ids) >= 2, f"fronta má menej ako 2 riadky ({len(ids)})"
    idx = await _first_row_with(page, ids, DOWNGRADE_MARKER, from_index=1)
    assert idx > 0, "za prvým riadkom nie je sporný bod s akciou Downgrade (seed/D4)"
    prev_id, target = ids[idx - 1], ids[idx]

    await _open_card(page, prev_id)
    net = await _recorder(page)

    await page.keyboard.press("j")
    await _wait_card(page, target)
    assert await _card_id(page) == target, (
        "j neposunul kartu na druhú položku fronty (kurzor sa neodvodil z data-id)"
    )

    net.clear()
    async with page.expect_response(
        lambda r: r.request.method == "POST" and r.url.split("?")[0].endswith("/decide"),
        timeout=10000,
    ) as resp_info:
        await page.keyboard.press("Shift+D")
    resp = await resp_info.value

    posts = net.review_posts(action="decide")
    assert len(posts) == 1, (
        f"⇧+d poslal {len(posts)} POST /decide namiesto 1; log={net.dump()}"
    )
    want_url = BASE + "/review-queue/" + target + "/decide"
    assert posts[0].url.split("?")[0] == want_url, (
        f"⇧+d mieril na {posts[0].url!r}, očakávame {want_url!r} (id z data-id karty)"
    )
    body = posts[0].post_data or ""
    assert "action=downgrade" in body, f"telo ⇧+d nemá action=downgrade: {body!r}"
    assert resp.status == 200, (
        f"decide nevrátilo fragment (status {resp.status}): {await resp.text()}"
    )

    await _wait_card_change(page, target)
    after = await _card_id(page)
    assert after and after != target, (
        f"po fragment swape ostala karta na rozhodnutom bode ({after!r})"
    )

    await _undo(page, target)  # stav pre ďalšie testy (pending aj D4 poradie)
    assert db_count(PENDING_SQL) == pending_before, (
        "undo po teste nevrátilo pending počet na pôvodnú hodnotu"
    )


async def test_shift_a_unproven_requires_two_steps(page, m7_seed):
    """(2) ⇧+a na cennom náleze: 1. stisk = 0 requestov + armed hint, 2. = confirm_step=2."""
    pending_before = db_count(PENDING_SQL)
    await _open_queue(page)

    ids = await _row_ids(page)
    idx = await _first_row_with(page, ids, TWO_STEP_MARKER)
    assert idx >= 0, "fronta nemá cenný nález s 2-krokovým potvrdením (seed)"
    target = ids[idx]
    await _open_card(page, target)

    net = await _recorder(page)
    await page.keyboard.press("Shift+A")
    await page.wait_for_timeout(400)

    assert net.all() == [], (
        f"1. stisk ⇧+a poslal request(y) — musí len ozbrojiť krok 1/2; log={net.dump()}"
    )
    hint = page.get_by_test_id(TWO_STEP_HINT)
    assert await hint.count() == 1, "karta nemá hint 1/2 (data-testid=review-two-step-hint)"
    assert await hint.is_visible(), "hint 1/2 nie je po 1. stisku ⇧+a viditeľný"
    armed = page.locator(CARD_SEL + " [data-review-two-step-armed]")
    assert await armed.count() == 1, "formulár nemá data-review-two-step-armed po 1. stisku"
    expanded = page.locator(CARD_SEL + ' [data-review-expanded="1"]')
    assert await expanded.count() >= 1, (
        "1. stisk ⇧+a nerozbalil survivors/dôkazy (data-review-expanded)"
    )

    net.clear()
    async with page.expect_response(
        lambda r: r.request.method == "POST" and r.url.split("?")[0].endswith("/decide"),
        timeout=10000,
    ) as resp_info:
        await page.keyboard.press("Shift+A")
    resp = await resp_info.value

    posts = net.review_posts(action="decide", item_id=target)
    assert len(posts) == 1, (
        f"2. stisk ⇧+a poslal {len(posts)} POST /decide na {target}; log={net.dump()}"
    )
    body = posts[0].post_data or ""
    assert "action=confirm" in body, f"2. stisk neposlal confirm: {body!r}"
    assert "confirm_step=2" in body, (
        f"2. stisk neposlal confirm_step=2 (server by vrátil 422): {body!r}"
    )
    assert resp.status == 200, (
        f"2-krokové potvrdenie nevrátilo fragment (status {resp.status}): {await resp.text()}"
    )

    await _undo(page, target)
    assert db_count(PENDING_SQL) == pending_before, (
        "undo po 2-krokovom potvrdení nevrátilo pending počet"
    )


async def test_z_outside_review_is_inert(page, m7_seed):
    """(3a) z na Prehľade a na Problémoch ⇒ 0 requestov, 0 toastov (mimo scope review)."""
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")
    net = await _recorder(page)

    await page.keyboard.press("z")
    await page.wait_for_timeout(400)
    assert net.all() == [], f"z na Overviewe poslal request(y): {net.dump()}"
    assert await _toasts(page) == [], (
        f"z na Prehľade zobrazil toast (mimo review nemá robiť nič): {await _toasts(page)}"
    )

    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table tbody tr")
    net = await _recorder(page)
    await page.keyboard.press("z")
    await page.wait_for_timeout(400)
    assert net.all() == [], f"z na Problémoch poslal request(y): {net.dump()}"
    assert await _toasts(page) == [], (
        f"z na Problémoch zobrazil toast (mimo review nemá robiť nič): {await _toasts(page)}"
    )


async def test_z_undoes_decision_within_five_seconds(page, m7_seed):
    """(3b) z v review ≤5 s po rozhodnutí ⇒ 1 POST /undo, bod je späť pending (+1)."""
    pending_before = db_count(PENDING_SQL)
    await _open_queue(page)

    ids = await _row_ids(page)
    idx = await _first_row_with(page, ids, DOWNGRADE_MARKER)
    assert idx >= 0, "fronta nemá sporný bod s akciou Downgrade (seed/D4)"
    target = ids[idx]
    await _open_card(page, target)

    net = await _recorder(page)
    async with page.expect_response(
        lambda r: r.request.method == "POST" and r.url.split("?")[0].endswith("/decide"),
        timeout=10000,
    ) as resp_info:
        await page.keyboard.press("Shift+D")
    assert (await resp_info.value).status == 200, "decide pred undo nevrátilo fragment"
    await _wait_card_change(page, target)
    # Úspešný toast dokazuje, že htmx:afterRequest už nastavil lastDecidedId —
    # bez toho by z nemalo čo vrátiť (a test by meral inú chybu).
    await page.wait_for_function(
        "() => Array.from(document.querySelectorAll('#toast-stack [data-toast-type]'))"
        ".some(t => (t.textContent || '').includes('Decided'))",
        timeout=5000,
    )

    net.clear()
    async with page.expect_response(
        lambda r: r.request.method == "POST" and r.url.split("?")[0].endswith("/undo"),
        timeout=10000,
    ) as undo_info:
        await page.keyboard.press("z")
    undo_resp = await undo_info.value
    assert undo_resp.status == 200, (
        f"z undo nevrátilo 200 (status {undo_resp.status}): {await undo_resp.text()}"
    )
    assert undo_resp.request.url.split("?")[0] == (
        BASE + "/review-queue/" + target + "/undo"
    ), f"z undo mieril na {undo_resp.request.url!r}"

    undo_posts = net.review_posts(action="undo")
    assert len(undo_posts) == 1, (
        f"z poslalo {len(undo_posts)} POST /undo namiesto 1; log={net.dump()}"
    )
    assert db_count(PENDING_SQL) == pending_before, (
        "z undo nevrátilo bod do pending (pending +1 sa nedostavil)"
    )
    await page.wait_for_function(
        "([testid, want]) => { const el = document.querySelector"
        "('[data-testid=\"' + testid + '\"]');"
        " const m = el ? (el.textContent || '').match(/\\d+/) : null;"
        " return !!m && Number(m[0]) === want; }",
        arg=[PENDING_TOTAL, pending_before],
        timeout=10000,
    )
    row = page.locator(ROW_SEL + '[data-id="' + target + '"]')
    assert await row.count() == 1, "vrátený bod nemá riadok vo fronte"
    assert await row.get_attribute("data-decided") is None, (
        "riadok vráteného bodu ostal označený ako rozhodnutý (data-decided)"
    )


async def test_unshifted_a_sends_no_request(page, m7_seed):
    """(4) samo `a` ⇒ 0 requestov (ochrana proti preklepu); toast s ⇧+a je povolený."""
    await _open_queue(page)
    net = await _recorder(page)

    await page.keyboard.press("a")
    await page.wait_for_timeout(400)

    assert net.all() == [], (
        f"nezmenené `a` poslalo request(y) — rozhodnutie musí vyžadovať ⇧; log={net.dump()}"
    )
    toasts = await _toasts(page)
    assert any("⇧+a" in t for t in toasts), (
        f"`a` bez Shiftu nemá tichý výsledok — čakáme upozornenie s ⇧+a; toasty={toasts}"
    )
    # issue #314: toast nesie EN „typo protection" (SK „ochrana proti preklepu" je preč).
    assert any("typo protection" in t for t in toasts), (
        f'toast `a` nemá EN „typo protection" (issue #314): toasty={toasts}'
    )
    assert not any("ochrana proti preklepu" in t for t in toasts), (
        f'toast `a` stále nesie SK „ochrana proti preklepu" (issue #314): toasty={toasts}'
    )


async def test_p_claims_current_item_with_toast(page, m7_seed):
    """(5a) p ⇒ POST /claim na data-id karty + toast; karta sa NESMIE posunúť."""
    await _open_queue(page)
    item_id = await _card_id(page)
    assert item_id, "focus karta nemá data-id"

    net = await _recorder(page)
    async with page.expect_response(
        lambda r: r.request.method == "POST" and "/claim" in r.url.split("?")[0],
        timeout=10000,
    ) as resp_info:
        await page.keyboard.press("p")
    resp = await resp_info.value
    assert resp.status == 200, (
        f"claim nevrátil 200 (status {resp.status}): {await resp.text()}"
    )
    posts = net.review_posts(action="claim")
    assert len(posts) == 1, f"p poslalo {len(posts)} POST /claim namiesto 1; log={net.dump()}"
    assert posts[0].url.split("?")[0] == BASE + "/review-queue/" + item_id + "/claim", (
        f"claim mieril na {posts[0].url!r}, očakávame id z data-id karty"
    )
    await page.wait_for_function(
        "() => Array.from(document.querySelectorAll('#toast-stack [data-toast-type]'))"
        ".some(t => (t.textContent || '').includes('Claimed'))",
        timeout=5000,
    )
    assert await _card_id(page) == item_id, (
        "prevzatie bodu posunulo kurzor fronty (claim nie je rozhodnutie)"
    )


async def test_kbdhelp_is_screen_scoped(page, m7_seed):
    """(5b) kbdhelp review = z/p/⇧+a…; Prehľad `z` (review-only) neinzeruje."""
    await _open_queue(page)
    await page.keyboard.press("?")
    dlg = page.get_by_test_id(KBDHELP)
    await dlg.wait_for(state="visible")
    rows = await dlg.locator("tbody tr").evaluate_all(
        "rows => rows.map(r => ({key: r.getAttribute('data-key') || '',"
        " label: r.getAttribute('data-label') || '',"
        " display: (r.children[0] ? r.children[0].textContent : '').trim()}))"
    )
    keys = [r["key"] for r in rows]
    for want in ("z", "p", "a", "d", "r", "u"):
        assert want in keys, f"kbdhelp review neinzeruje {want!r}; keys={keys}"
    displays = " ".join(r["display"] for r in rows)
    for combo in ("⇧+a", "⇧+d", "⇧+r", "⇧+u"):
        assert combo in displays, f"kbdhelp review neukazuje {combo}; displays={displays}"

    # issue #314: data-label riadku ⇧+d je EN „Downgrade to UNRESOLVED".
    by_key = {r["key"]: r for r in rows}
    assert "d" in by_key, f"kbdhelp review nemá riadok ⇧+d; keys={keys}"
    downgrade_label = by_key["d"]["label"]
    assert "Downgrade to UNRESOLVED" in downgrade_label, (
        f'kbdhelp ⇧+d nemá EN label „Downgrade to UNRESOLVED" (issue #314): '
        f"{downgrade_label!r}"
    )
    assert "Downgrade na" not in downgrade_label, (
        f'kbdhelp ⇧+d stále nesie SK „Downgrade na" (issue #314): {downgrade_label!r}'
    )

    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")
    await page.keyboard.press("?")
    dlg = page.get_by_test_id(KBDHELP)
    await dlg.wait_for(state="visible")
    dash_keys = await dlg.locator("tbody tr").evaluate_all(
        "rows => rows.map(r => r.getAttribute('data-key') || '')"
    )
    assert "z" not in dash_keys, (
        f"kbdhelp Prehľadu inzeruje review-only `z`: keys={dash_keys}"
    )
    assert "p" not in dash_keys, (
        f"kbdhelp Prehľadu inzeruje review-only `p`: keys={dash_keys}"
    )
async def test_row_click_selects_matching_card(page, m7_seed):
    """issue #340: klik na riadok fronty vyberie JEHO bod do focus karty.

    Riadok má hx-trigger="openReviewCard" (vlastná udalosť, žiadny eval) a klik
    deleguje app.js s guardom a,button — preto sa správanie nemení pod CSP bez
    'unsafe-eval' (pred #340 podmienkový trigger pod CSP zhodil guard).
    """
    await page.goto(BASE + "/review-queue")
    rows = page.get_by_test_id("review-queue-row")
    await rows.first.wait_for()
    n = await rows.count()
    assert n >= 2, f"seed potrebuje aspoň 2 riadky fronty, má {n}"
    want = await rows.nth(1).get_attribute("data-id")
    assert want, "2. review-queue-row nemá data-id"

    # Klik na text riadku (mimo a/button) = výber práve tohto bodu.
    await rows.nth(1).locator(".qrow-text").click()
    await page.wait_for_function(
        """(id) => {
          const c = document.querySelector('[data-testid="review-focus-card"]');
          return !!c && c.getAttribute('data-id') === id;
        }""",
        arg=want,
        timeout=5000,
    )
    card = page.get_by_test_id("review-focus-card")
    assert await card.get_attribute("data-id") == want, (
        f"focus karta ukazuje {await card.get_attribute('data-id')}, očakávame {want}"
    )


# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (issue #340: test_row_click_selects_matching_card — klik na riadok fronty vyberie jeho ?item= do focus karty cez vlastnú udalosť "openReviewCard"; žiadny Function()/eval pod CSP)
