"""Vizuálna parita Review inboxu s prototypom v1.2 — invertované proporcie stĺpcov (issue #318/UI-23).

Referencia parity je ZAMRZNUTÝ artefakt `docs/ux/prototyp-v1.2.html` (sekcia
`#v-review`, riadky 249-315, 560-575, 738-790). Test nekontroluje pixel-diff,
ale geometrické a štrukturálne invarianty čitateľné z layoutu a computed style
@1440×900.

AK #318 (verbatim):
  1. Šírka focus karty `[data-testid="review-focus-card"]` je VÄČŠIA než šírka
     zoznamu `[data-testid="review-queue-column"]` (`focus_w > queue_w`),
     minimálne `focus_w >= 750 px` (fronta je kompaktný stĺpec ~340-420 px).
  2. Priemerná výška riadku `[data-testid="review-queue-row"]` je `<= 42 px`
     (kompaktný jednoriadkový zoznam).
  3. Každé akčné tlačidlo v `[data-testid="review-focus-actions"]` nesie
     viditeľný `<kbd>` element (skratka) a žiadne nemá plnú tyrkysovú výplň
     `rgb(45, 212, 191)` (NOC outlined).
  4. `document.documentElement.scrollHeight <= 1400` (AC6 z #297 zachované).
  5. `test_67_review_inbox.py`, `test_68_review_keys.py` a
     `test_95_en_ui_baseline.py` sú 100 % zelené — tie sa spúšťajú separátne,
     tento súbor meria LEN geometriu a štruktúru.

Nad rámec AK test stráži aj telo issue #318 („Zistené defekty" body 4 a 5):
hlavička je jedna kompaktná `.panel.rev-head` lišta s `.sr-only` h1 (nie
neorámovaný 3-riadkový blok), fronta aj focus karta sú v `.panel` ráme,
focus karta má `.focus-sec` oddeľovače a 2-krokové potvrdenie kreslí červený
rám z tokenu `--p1` (prototyp `.decide .btn.armed`).

Selektory: `data-testid` tam, kde existuje; `.panel`, `.panel-h`, `.rev-head`,
`.focus-sec` a `.sr-only` sú VERBATIM triedy z issue textu (kontrakt markupu,
rovnaká výnimka ako `.stage` v test_97/test_98).
"""
import pytest

from conftest import BASE

VIEWPORT = {"width": 1440, "height": 900}

LAYOUT = '[data-testid="review-layout"]'
QUEUE = '[data-testid="review-queue-column"]'
ROWS = '[data-testid="review-queue-row"]'
CARD = '[data-testid="review-focus-card"]'
ACTIONS = '[data-testid="review-focus-actions"]'
HEADER = '[data-testid="review-queue-header"]'
HEADER_NOTE = '[data-testid="review-calibration-note"]'

# AC prahy (verbatim z issue #318)
FOCUS_MIN_W = 750
QUEUE_MIN_W = 340
QUEUE_MAX_W = 420
ROW_MEAN_MAX = 42
SCROLL_MAX = 1400
TEAL = "rgb(45, 212, 191)"

# 2-krokové potvrdenie drží app.js na formulári (issue #298/UI-13) — prototypový
# `.armed` rám sa naň lepí cez CSS, bez ďalšieho JS.
ARMED_FORM = "[data-review-two-step-armed]"
TWO_STEP = '[data-review-two-step="1"]'


async def _open(page, path="/review-queue"):
    """Review inbox @1440×900 (plný server render, žiadny skeleton)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + path)
    await page.wait_for_load_state("networkidle")
    await page.locator(ROWS).first.wait_for()
    await page.locator(CARD).wait_for()


async def _box(page, locator, name):
    box = await locator.bounding_box()
    assert box is not None, f"{name}: bounding_box() = None (element sa nevykreslil)"
    return box


async def _token_color(page, token):
    """Computed farba pre CSS token (getComputedStyle nad :root premennou)."""
    value = await page.evaluate(
        """(t) => {
          const probe = document.createElement('div');
          probe.style.color = 'var(' + t + ')';
          document.body.appendChild(probe);
          const c = getComputedStyle(probe).color;
          probe.remove();
          return c;
        }""",
        token,
    )
    assert value.startswith("rgb"), f"{token}: computed color = {value!r}"
    return value


async def _mean_row_height(page):
    heights = await page.locator(ROWS).evaluate_all(
        "rows => rows.map(r => r.getBoundingClientRect().height)"
    )
    assert heights, "fronta nemá žiadne [data-testid=\"review-queue-row\"] riadky"
    return sum(heights) / len(heights)


async def test_focus_column_dominates_queue(page, m7_seed):
    """AK 1: focus karta > fronta, focus_w >= 750 px, fronta 340-420 px."""
    await _open(page)

    queue = await _box(page, page.locator(QUEUE), "review-queue-column")
    card = await _box(page, page.locator(CARD), "review-focus-card")

    assert card["width"] > queue["width"], (
        f"proporcie sú OTOČENÉ: fronta {queue['width']:.0f} px, focus karta "
        f"{card['width']:.0f} px — AK #318 žiada focus_w > queue_w (fronta je "
        f"úzky skenovateľný stĺpec, karta hlavný priestor)"
    )
    assert card["width"] >= FOCUS_MIN_W, (
        f"focus karta je široká {card['width']:.0f} px — AK #318 žiada >= "
        f"{FOCUS_MIN_W} px (dnes zúžená na 480 px, issue bod 1)"
    )
    assert QUEUE_MIN_W <= queue["width"] <= QUEUE_MAX_W, (
        f"fronta je široká {queue['width']:.0f} px — issue #318 krok 2 žiada "
        f"{QUEUE_MIN_W}-{QUEUE_MAX_W} px"
    )


async def test_queue_rows_single_line_compact(page, m7_seed):
    """AK 2: priemerná výška qrow <= 42 px (jednoriadkový kompaktný zoznam)."""
    await _open(page)

    mean = await _mean_row_height(page)
    assert mean <= ROW_MEAN_MAX, (
        f"priemerná výška qrow = {mean:.1f} px — AK #318 žiada <= "
        f"{ROW_MEAN_MAX} px (dnes 2-3 riadky: inline kind badge + "
        f"overflow-wrap: anywhere, issue bod 2)"
    )


async def test_queue_rows_text_single_line_ellipsis(page, m7_seed):
    """Issue bod 3: .qrow-text je jednoriadkový s ellipsis (žiadne zalamovanie)."""
    await _open(page)

    styles = await page.locator(ROWS + " .qrow-text").first.evaluate(
        """(el) => {
          const s = getComputedStyle(el);
          return {ws: s.whiteSpace, overflow: s.overflow, ellipsis: s.textOverflow};
        }"""
    )
    assert styles["ws"] == "nowrap", (
        f".qrow-text white-space = {styles['ws']!r} — issue #318 krok 3 žiada "
        f"nowrap (fronta stratila skenovateľnosť zalamovaním)"
    )
    assert styles["ellipsis"] == "ellipsis", (
        f".qrow-text text-overflow = {styles['ellipsis']!r} — očakávam ellipsis"
    )


async def test_every_action_button_has_kbd_and_no_solid_teal(page, m7_seed):
    """AK 3: každé akčné tlačidlo má viditeľný <kbd>, žiadne plná teal výplň."""
    await _open(page)

    actions = page.locator(ACTIONS)
    assert await actions.count() == 1, (
        "karta nemá [data-testid=\"review-focus-actions\"] — akcie chýbajú"
    )
    buttons = actions.locator("button")
    count = await buttons.count()
    assert count >= 3, f"akčná lišta má len {count} tlačidlá — očakávam >= 3 (+ claim)"

    for i in range(count):
        btn = buttons.nth(i)
        label = (await btn.inner_text()).strip().replace("\n", " ")
        kbd = btn.locator("kbd")
        assert await kbd.count() == 1, (
            f"akčné tlačidlo {label!r} nemá <kbd> glyf — AK #318 bod 3 žiada "
            f"⇧d/⇧a/⇧r/⇧u na akciách a p na claim"
        )
        assert await kbd.first.is_visible(), (
            f"<kbd> v tlačidle {label!r} nie je viditeľný"
        )
        bg = await btn.evaluate("(el) => getComputedStyle(el).backgroundColor")
        assert bg != TEAL, (
            f"tlačidlo {label!r} má plnú tyrkysovú výplň {bg} — AK #318 žiada "
            f"NOC outlined (žiadny rgb(45, 212, 191) fill)"
        )


async def test_page_scroll_height_under_1400(page, m7_seed):
    """AK 4: documentElement.scrollHeight <= 1400 px (AC6 z #297 zachované)."""
    await _open(page)

    height = await page.evaluate("() => document.documentElement.scrollHeight")
    assert height <= SCROLL_MAX, (
        f"scrollHeight = {height} px — AK #318 bod 4 žiada <= {SCROLL_MAX} px "
        f"(interný scroll fronty sa nesmie vrátiť na stenu formulárov)"
    )


async def test_header_is_compact_panel_with_sr_only_h1(page, m7_seed):
    """Issue bod 4: hlavička = jedna `.panel.rev-head` lišta, h1 je `.sr-only`."""
    await _open(page)

    header = page.locator(HEADER)
    assert await header.count() == 1, "chýba [data-testid=\"review-queue-header\"]"
    classes = (await header.get_attribute("class") or "").split()
    assert "panel" in classes and "rev-head" in classes, (
        f"hlavička nemá triedy .panel.rev-head (má {classes}) — issue #318 krok 1 "
        f"žiada kompaktnú orámovanú lištu namiesto neorámovaného 3-riadkového bloku"
    )

    box = await _box(page, header, "review-queue-header")
    assert box["height"] <= 72, (
        f"hlavička je vysoká {box['height']:.0f} px — kompaktná lišta má byť "
        f"jeden riadok (issue #318 krok 1: padding 9/14 px, 11.5 px mono)"
    )

    h1_class = await page.locator("h1").first.get_attribute("class") or ""
    assert "sr-only" in h1_class.split(), (
        f"<h1> nemá triedu .sr-only (class={h1_class!r}) — issue #318 krok 1 "
        f"žiada h1 vizuálne skryté (42 px nadpis je preč)"
    )


async def test_queue_and_focus_are_panels_with_sections(page, m7_seed):
    """Issue bod 5: fronta v `.panel` + `.panel-h`, karta má `.focus-sec` sekcie."""
    await _open(page)

    queue_classes = (await page.locator(QUEUE).get_attribute("class") or "").split()
    assert "panel" in queue_classes, (
        f"fronta nemá .panel rám (class={queue_classes}) — issue #318 krok 2"
    )
    assert await page.locator(QUEUE + " .panel-h").count() == 1, (
        "fronta nemá .panel-h hlavičku („Waiting for you“ | „impact × TTL · j/k“)"
    )

    card_classes = (await page.locator(CARD).get_attribute("class") or "").split()
    assert "panel" in card_classes, (
        f"focus karta nemá .panel rám (class={card_classes}) — issue #318 krok 4"
    )
    sections = await page.locator(CARD + " .focus-sec").count()
    assert sections >= 2, (
        f"focus karta má {sections} .focus-sec sekcie — issue #318 krok 4 žiada "
        f"hairline oddeľovače (Verifier objection / Survivors / Evidence / "
        f"Investigation / TTL)"
    )


async def test_two_step_confirmation_arms_red_frame(page, m7_seed):
    """Issue bod 4: 2-krokové potvrdenie kreslí červený `.armed` rám (token --p1)."""
    item_id = m7_seed["unproven_id"]
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + "/review-queue?item=" + item_id)
    await page.wait_for_function(
        "([sel, id]) => { const c = document.querySelector(sel);"
        " return !!c && c.getAttribute('data-id') === id; }",
        arg=[CARD, item_id],
        timeout=10000,
    )

    form = page.locator(CARD + " " + TWO_STEP)
    assert await form.count() == 1, (
        "karta cenného nálezu nemá 2-krokové potvrdenie (data-review-two-step)"
    )

    await page.keyboard.press("Shift+A")
    await page.wait_for_timeout(400)

    armed = page.locator(CARD + " " + ARMED_FORM)
    assert await armed.count() == 1, (
        "po 1. stisku ⇧+a formulár nemá data-review-two-step-armed (app.js hook)"
    )

    border = await armed.locator("button").first.evaluate(
        "(el) => getComputedStyle(el).borderTopColor"
    )
    p1 = await _token_color(page, "--p1")
    assert border == p1, (
        f"ozbrojený krok 2/2 nemá červený rám: border {border!r}, token --p1 "
        f"{p1!r} — issue #318 krok 4 žiada .armed (2-krokové potvrdenie) podľa "
        f"prototypu .decide .btn.armed"
    )


# Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #318/UI-23: RED test — geometrické AK review inboxu: focus >= 750 px a
#  širší než fronta, priemerný qrow <= 42 px, kbd glyfy + žiadna solid teal
#  výplň, scrollHeight <= 1400 px, panelové rámy + .focus-sec a červený .armed
#  rám 2-krokového potvrdenia; test meria LEN geometriu a štruktúru)
