# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
"""Review inbox (issue #297/UI-12, vlna F3).

Akceptačné kritériá issue #297 (verbatim) a ich pokrytie:
  (1) „fronta je ľavý stĺpec (bbox.x fronty < bbox.x karty)" —
      test_queue_left_column_and_header_true_counts.
  (2) „Hlavička zobrazuje pending == db_count(pending)" (+ per-kind počty) —
      ten istý test; očakávané čísla idú z DB (db_count), nikdy z konštanty.
  (3) „po kliknutí načieraj je počet riadkov == min(50, pending) a text
      ‚+ X ďalších' == pending − zobrazené" —
      test_load_more_reaches_50_with_true_remaining_text.
  (4) „Disputed karta má zvýraznené tlačidlo Downgrade, unproven karta
      Uzavrieť ako nález. Unproven bez expires_at zobrazí ‚bez expirácie'
      (nie ‚0d 0h')" — test_disputed_card_primary_downgrade +
      test_unproven_card_primary_close_and_no_expiry_ttl.
  (5) „Klik na dôkaz v karte položky A nikdy nezobrazí excerpt inej
      investigácie (data-investigation na popover)" —
      test_evidence_click_never_shows_other_investigation.
  (6) „document.body.scrollHeight pri ≥50 pending a viewporte 1440×900
      je ≤ 1400 px" — test_body_scroll_height_under_1400_with_50_rows.
  (7) deep-link `?item={id}` (cieľ UI-9 ⚑ odkazu) —
      test_deep_link_item_opens_matching_focus_card.
  Bonus (risk z issue, len ak nie je flaky): opakované decide na to isté id
  ⇒ 409 + fragment chyby; undo do 5 s vráti bod do pending —
  test_repeated_decide_same_id_returns_409_and_undo_restores.

Selektory sú VÝHRADNE data-testid (kebab-case); `data-id`, `data-investigation`
a trieda `review-primary` sú len hodnoty, ktoré test číta. Očakávané počty
a id seed riadkov idú z DB (`m7_seed` fixture + `db_count`), nikdy z konštánt.
"""

import re

from conftest import BASE, db_count

ROW = "review-queue-row"
ROW_SEL = '[data-testid="review-queue-row"]'
QUEUE_COLUMN = "review-queue-column"
FOCUS_CARD = "review-focus-card"
PENDING_TOTAL = "review-pending-total"
PENDING_DISPUTED = "review-pending-disputed"
PENDING_UNPROVEN = "review-pending-unproven"
LOAD_MORE = "review-queue-load-more"
MORE_COUNT = "review-queue-more-count"
TTL = "review-focus-ttl"
DOWNGRADE_BTN = "review-action-downgrade-button"
CLOSE_BTN = "review-action-close-button"
EVIDENCE_LINK = "review-evidence-link"
EVIDENCE_SLOT = "review-evidence-slot"
EVIDENCE_POP = "m7-evidence-pop"
EVIDENCE_EXCERPT = "m7-evidence-excerpt"
INV_LINK = "review-focus-investigation-link"
ACTION_ERROR = "review-action-error"

# Strana fronty je súčasťou kontraktu issue #297 („page 25 + hx-get offset"),
# preto test počíta s 25 riadkami pred klikom na „načierrať" a s 50 po ňom.
PAGE_SIZE = 25

PENDING_SQL = "SELECT count(*) FROM review_queue WHERE status = 'pending'"
DISPUTED_SQL = (
    "SELECT count(*) FROM review_queue WHERE status = 'pending' "
    "AND kind = 'disputed_proven'"
)
UNPROVEN_SQL = (
    "SELECT count(*) FROM review_queue WHERE status = 'pending' "
    "AND kind = 'unproven_finding'"
)


def _last_int(text):
    """Posledné celé číslo vo viditeľnom texte (label + hodnota v jednom span)."""
    found = re.findall(r"\d+", text)
    assert found, f"v texte {text!r} nie je žiadne číslo"
    return int(found[-1])


def _class_tokens(raw):
    return set((raw or "").split())


async def _open_inbox(page):
    await page.goto(BASE + "/review-queue")
    await page.get_by_test_id(ROW).first.wait_for()


async def _wait_rows(page, want):
    """Počet riadkov fronty == want (htmx append je asynchrónny)."""
    await page.wait_for_function(
        "([sel, n]) => document.querySelectorAll(sel).length === n",
        arg=[ROW_SEL, want],
        timeout=15000,
    )


async def _open_item(page, item_id):
    await page.goto(BASE + "/review-queue?item=" + item_id)
    card = page.get_by_test_id(FOCUS_CARD)
    await card.wait_for()
    return card


async def test_queue_left_column_and_header_true_counts(page, m7_seed):
    """(1)+(2) fronta = ľavý stĺpec; hlavička == pravé COUNT(*) z DB (D3)."""
    pending = db_count(PENDING_SQL)
    disputed = db_count(DISPUTED_SQL)
    unproven = db_count(UNPROVEN_SQL)
    assert pending == m7_seed["counts"]["review_pending"], (
        "seed fixture a DB sa rozchádzajú v pending počte — DB reset chýba"
    )
    assert pending >= 50, f"AC vyžaduje aspoň 50 pending bodov, DB má {pending}"
    assert disputed + unproven == pending, (
        f"per-kind počty ({disputed}+{unproven}) nesedia s pending ({pending})"
    )

    await _open_inbox(page)

    queue_box = await page.get_by_test_id(QUEUE_COLUMN).bounding_box()
    card_box = await page.get_by_test_id(FOCUS_CARD).bounding_box()
    assert queue_box and card_box, "bounding box fronty alebo karty chýba"
    assert queue_box["x"] < card_box["x"], (
        f"fronta nie je ľavý stĺpec: bbox.x fronty={queue_box['x']:.1f} "
        f">= bbox.x karty={card_box['x']:.1f}"
    )

    total_text = await page.get_by_test_id(PENDING_TOTAL).inner_text()
    assert _last_int(total_text) == pending, (
        f"hlavička ukazuje pending {total_text!r}, DB má {pending} "
        f"(seed 30, nie 10 ani 6 — D3)"
    )
    disputed_text = await page.get_by_test_id(PENDING_DISPUTED).inner_text()
    unproven_text = await page.get_by_test_id(PENDING_UNPROVEN).inner_text()
    assert _last_int(disputed_text) == disputed, (
        f"hlavička sporné {disputed_text!r}, DB má {disputed}"
    )
    assert _last_int(unproven_text) == unproven, (
        f"hlavička nálezy {unproven_text!r}, DB má {unproven}"
    )


async def test_load_more_reaches_50_with_true_remaining_text(page, m7_seed):
    """(3) page 25 → „načierrať" ⇒ rows == min(50, pending), „+ X ďalších" == pending − shown."""
    pending = db_count(PENDING_SQL)
    first_page = min(PAGE_SIZE, pending)
    after_more = min(PAGE_SIZE * 2, pending)

    await _open_inbox(page)
    await _wait_rows(page, first_page)

    await page.get_by_test_id(LOAD_MORE).click()
    await _wait_rows(page, after_more)

    assert await page.get_by_test_id(ROW).count() == after_more, (
        f"po načítaní má fronta {after_more} riadkov, očakávame min(50, {pending})"
    )

    more_text = await page.get_by_test_id(LOAD_MORE).inner_text()
    want_remaining = pending - after_more
    assert _last_int(more_text) == want_remaining, (
        f"text načítania {more_text!r} neukazuje pending − zobrazené = {want_remaining}"
    )

    shown_text = await page.get_by_test_id(MORE_COUNT).inner_text()
    numbers = [int(n) for n in re.findall(r"\d+", shown_text)]
    assert numbers == [after_more, pending], (
        f"čítanie zobrazených {shown_text!r} neukazuje {after_more} z {pending}"
    )


async def test_disputed_card_primary_downgrade(page, m7_seed):
    """(4a) sporná karta: Downgrade je primary (D4), cudzia akcia sa neponúka."""
    card = await _open_item(page, m7_seed["disputed_id"])
    assert await card.get_attribute("data-id") == m7_seed["disputed_id"]

    downgrade = page.get_by_test_id(DOWNGRADE_BTN)
    await downgrade.wait_for()
    assert "review-primary" in _class_tokens(await downgrade.get_attribute("class")), (
        "sporná karta nemá Downgrade zvýraznený ako primary (D4)"
    )
    assert await page.get_by_test_id(CLOSE_BTN).count() == 0, (
        "sporná karta nesmie ponúkať zatvorenie ako nález (iný druh)"
    )


async def test_unproven_card_primary_close_and_no_expiry_ttl(page, m7_seed):
    """(4b+c) cenný nález: primary = Uzavrieť ako nález; NULL TTL = „bez expirácie"."""
    item_id = m7_seed["unproven_id"]
    card = await _open_item(page, item_id)
    assert await card.get_attribute("data-id") == item_id

    close = page.get_by_test_id(CLOSE_BTN)
    await close.wait_for()
    assert "review-primary" in _class_tokens(await close.get_attribute("class")), (
        "cenný nález nemá Uzavrieť ako nález zvýraznené ako primary (D4)"
    )
    assert await page.get_by_test_id(DOWNGRADE_BTN).count() == 0, (
        "cenný nález nesmie ponúkať Downgrade (iný druh)"
    )

    ttl = (await page.get_by_test_id(TTL).inner_text()).strip()
    assert ttl == "no expiry", (
        f"unproven bez expires_at ukazuje {ttl!r}, očakávame „bez expirácie“"
    )
    assert not re.search(r"\d+\s*d\s+\d+\s*h", ttl), (
        f"regresná trieda K-1: TTL NULL vykreslený ako {ttl!r} („0d 0h“)"
    )


async def test_evidence_click_never_shows_other_investigation(page, m7_seed):
    """(5) klik na dôkaz v karte A ⇒ popover s data-investigation karty A."""
    card = await _open_item(page, m7_seed["unproven_id"])
    card_inv = await page.get_by_test_id(EVIDENCE_SLOT).get_attribute("data-investigation")
    assert card_inv, "karta nemá data-investigation väzbu (nález D)"

    link = page.get_by_test_id(EVIDENCE_LINK).first
    await link.wait_for()
    evidence_id = await link.get_attribute("data-evidence-id")
    assert evidence_id, "odkaz na dôkaz nemá data-evidence-id"

    await link.click()
    pop = page.get_by_test_id(EVIDENCE_POP)
    await pop.wait_for(state="visible")

    assert await pop.get_attribute("data-investigation") == card_inv, (
        "popover ukázal excerpt inej investigácie, než akú nesie karta A "
        f"({await pop.get_attribute('data-investigation')!r} != {card_inv!r})"
    )
    assert await pop.get_attribute("data-evidence-id") == evidence_id, (
        "popover neniesol dôkaz, na ktorý sa kliklo (náhrada iným excerptom)"
    )
    assert await page.get_by_test_id(EVIDENCE_EXCERPT).inner_text(), (
        "popover vlastného dôkazu nemá excerpt"
    )

    href = await page.get_by_test_id(INV_LINK).get_attribute("href")
    assert href == "/investigations/" + card_inv, (
        f"odkaz na investigáciu {href!r} nesedí s väzbou karty {card_inv!r}"
    )
    assert await card.get_attribute("data-id") == m7_seed["unproven_id"]


async def test_body_scroll_height_under_1400_with_50_rows(page, m7_seed):
    """(6) 1440×900 a ≥50 zobrazených pending ⇒ body.scrollHeight ≤ 1400 px."""
    pending = db_count(PENDING_SQL)
    shown = min(PAGE_SIZE * 2, pending)
    assert shown >= 50, f"na meranie výšky treba ≥50 pending, DB má {pending}"

    await page.set_viewport_size({"width": 1440, "height": 900})
    await _open_inbox(page)
    await page.get_by_test_id(LOAD_MORE).click()
    await _wait_rows(page, shown)

    height = await page.evaluate("() => document.body.scrollHeight")
    assert height <= 1400, (
        f"stránka má {height} px pri {shown} pending (AC ≤ 1400) — vracia sa "
        "20 916 px stena, ktorú mal inbox nahradiť"
    )


async def test_deep_link_item_opens_matching_focus_card(page, m7_seed):
    """(7) /review-queue?item={id} ⇒ focus karta nesie presne to id (deep-link)."""
    item_id = m7_seed["unproven_id"]
    card = await _open_item(page, item_id)
    assert await card.get_attribute("data-id") == item_id, (
        "deep-link ?item= neotvoril požadovanú položku"
    )
    assert item_id in page.url, f"výber sa nestratil z URL: {page.url}"


async def test_repeated_decide_same_id_returns_409_and_undo_restores(page, m7_seed):
    """Bonus (risk #297): druhé decide na to isté id ⇒ 409 + fragment chyby; undo v okne 5 s vráti pending.

    HX volania idú cez page.request (zdieľa session cookies), aby test nemusel
    klikať formulár a aby undo stihlo 5 s okno. Test je sebazáchovný: po sebe
    zavolá undo, takže pending počet ostane na hodnote zo seedu.
    """
    pending_before = db_count(PENDING_SQL)
    item_id = m7_seed["disputed_id"]
    decide_url = BASE + "/review-queue/" + item_id + "/decide"
    hx = {"HX-Request": "true"}

    first = await page.request.post(decide_url, form={"action": "downgrade"}, headers=hx)
    assert first.status == 200, (
        f"prvé rozhodnutie nevrátilo fragment (status {first.status}): {await first.text()}"
    )
    first_body = await first.text()
    m = re.search(r'data-testid="review-focus-card" data-id="([0-9a-f-]+)"', first_body)
    assert m and m.group(1) != item_id, (
        "fragment po rozhodnutí neponúkol ďalšiu položku (auto-advance)"
    )

    second = await page.request.post(decide_url, form={"action": "downgrade"}, headers=hx)
    second_body = await second.text()
    assert second.status == 409, (
        f"druhé rozhodnutie nevrátilo 409 (status {second.status}): {second_body}"
    )
    assert 'data-testid="' + ACTION_ERROR + '"' in second_body, (
        "409 neprišiel ako fragment chyby pre toast „už rozhodnuté“"
    )

    undo = await page.request.post(
        BASE + "/review-queue/" + item_id + "/undo", form={}, headers=hx
    )
    assert undo.status == 200, (
        f"undo do 5 s nevrátilo 200 (status {undo.status}): {await undo.text()}"
    )
    assert db_count(PENDING_SQL) == pending_before, (
        "undo nevrátil bod do pending (pending počet sa nezrovnal)"
    )
    feedback = db_count(
        "SELECT count(*) FROM investigation_feedback WHERE investigation_id = "
        f"(SELECT investigation_id FROM review_queue WHERE id = '{item_id}')"
    )
    assert feedback == 0, "undo nezmazal feedback riadok (LD2)"
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
