"""Vizuálna parita Detailu investigácie s prototypom v1.2 (issue #319/UI-24).

Referencia parity je ZAMRZNUTÝ artefakt `docs/ux/prototyp-v1.2.html` (sekcia
`#v-investigacia`, riadky 207-248 a 460-558). Test nekontroluje pixel-diff,
ale geometrické a štrukturálne invarianty čitateľné z layoutu a computed
style @1440×900 — rovnaká metóda ako test_97/98/99.

AK #319 (verbatim):
  1. `[data-testid="receipt-panel"]` leží v pravom stĺpci `.inv-side`
     (bbox.x > inv_main.x + inv_main.width - 10).
  2. Na terminálnej investigácii sa nevykresľuje text
     `Live progress stream - unavailable`.
  3. Každá karta hypotézy `[data-testid="hyp-row"]` používa 2-stĺpcový grid
     (`display === "grid"`).
  4. `[data-testid="inv-banner"]`, `[data-testid="inv-stepper"]` aj začiatok
     `.inv-layout` sú nad ohybom (`inv_layout.y < 360 px`).

Nad rámec AK test stráži aj telo issue #319 („Zistené defekty" body 1-4):
duplicitný 13-riadkový `section.invest-header` je zbalený v `<details>` pravého
stĺpca (nie druhý raz v `.inv-main`), verdict `<dl>` už neopakuje Root cause /
Verifier verdict z banneru, banner je 1 px panel (žiadny 4 px pruh) s 17 px
mono verdiktom a pravo-zarovnanými metrikami, stepper sú ohraničené mono čipy,
split-karta hypotézy má 112 px farebný ľavý stĺpec a receipt stojí NAD
Feedbackom. Výška stránky má cieľ ~1050-1300 px (pred #319: 2236 px).

Selektory: `data-testid` tam, kde existuje; `.inv-layout`, `.inv-main`,
`.inv-side`, `.inv-bar`, `.hyp-kind`, `.hyp-body`, `.panel-h` a `details.raw-meta`
sú VERBATIM triedy z issue textu (kontrakt markupu, rovnaká výnimka ako
`.stage` v test_97/test_98). Seed 1225 (m7_seed) = reported investigácia
s reportom, dvomi hypotézami a jedným dôkazom v receipt paneli.
"""
from conftest import BASE

VIEWPORT = {"width": 1440, "height": 900}

INV = "00000000-0000-7000-8000-000000001225"
INV_NO_REPORT = "00000000-0000-7000-8000-000000001201"

BANNER = '[data-testid="inv-banner"]'
STEPPER = '[data-testid="inv-stepper"]'
LAYOUT = ".inv-layout"
MAIN = ".inv-main"
SIDE = ".inv-side"
RECEIPT = '[data-testid="receipt-panel"]'
HYP_ROW = '[data-testid="hyp-row"]'
HYP_KIND = ".hyp-kind"
HYP_BODY = ".hyp-body"
BEH = '[data-testid="beh-panel"]'
STOP = '[data-testid="inv-stop"]'
STOP_HINT = '[data-testid="inv-stop-hint"]'
EVIDENCE_SLOT = '[data-testid="inv-evidence-slot"]'
FEEDBACK = "section.feedback"
RAW_META = "details.raw-meta"
VERDICT = "section.verdict"

# AK #319 telo issue: cieľ výšky stránky ~1050-1300 px (pred #319: 2236 px).
SCROLL_TARGET_MAX = 1400
# AK #319 bod 4: banner + stepper + začiatok layoutu nad ohybom.
LAYOUT_TOP_MAX = 360
# Prototyp v1.2 `.hyp`: ľavý farebný stĺpec 112 px.
HYP_KIND_W = 112
# Pravý stĺpec `minmax(300px, 1fr)`, hlavný `minmax(0, 2fr)`.
SIDE_MIN_W = 300
MAIN_SIDE_RATIO = 1.6


async def _open(page, inv=INV):
    """Detail investigácie @1440×900 (plný server render, žiadny skeleton)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(f"{BASE}/investigations/{inv}")
    await page.wait_for_load_state("networkidle")
    await page.locator(LAYOUT).wait_for()
    return page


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


async def _computed(page, locator, prop):
    value = await locator.evaluate("(el, p) => getComputedStyle(el)[p]", prop)
    assert value, f"computed {prop} = {value!r}"
    return value


async def test_receipt_panel_in_right_column(page, m7_seed):
    """AK 1: receipt panel je v pravom stĺpci `.inv-side`, nie pod hypotézami."""
    await _open(page)
    side_receipt = page.locator(f"{SIDE} {RECEIPT}")
    assert await side_receipt.count() == 1, (
        "receipt panel nie je práve raz v `.inv-side` — issue #319 krok 3 žiada "
        "Evidence receipt v pravom stĺpci pod kartou Run (dnes vľavo pod hypotézami)"
    )
    assert await page.locator(f"{MAIN} {RECEIPT}").count() == 0, (
        "receipt panel ostal v hlavnom stĺpci `.inv-main` (duplicita alebo nepresunutý panel)"
    )

    main = await _box(page, page.locator(MAIN), "inv-main")
    side = await _box(page, page.locator(SIDE), "inv-side")
    receipt = await _box(page, page.locator(RECEIPT), "receipt-panel")

    assert receipt["x"] > main["x"] + main["width"] - 10, (
        f"receipt-panel x={receipt['x']:.0f} nie je vpravo od hlavného stĺpca "
        f"(main končí na {main['x'] + main['width']:.0f}) — AK #319 bod 1"
    )
    assert side["width"] >= SIDE_MIN_W, (
        f"pravý stĺpec je široký {side['width']:.0f} px — issue #319 krok 3 žiada "
        f"minmax({SIDE_MIN_W}px, 1fr)"
    )
    assert main["width"] >= side["width"] * MAIN_SIDE_RATIO, (
        f"proporcie {main['width']:.0f} : {side['width']:.0f} — issue #319 krok 3 "
        "žiada hlavný stĺpec minmax(0, 2fr) proti pravému minmax(300px, 1fr)"
    )

    # Prázdny excerpt slot je podľa UI-15 skrytý (žiadny prázdny box) — geometriu
    # nemá; overuje sa DOM poradie v pravom stĺpci: slot PRED kartou Run.
    assert await page.locator(f"{SIDE} {EVIDENCE_SLOT}").count() == 1, (
        "excerpt slot (#inv-evidence-slot) nie je dieťa `.inv-side`"
    )
    slot_before_run = await page.evaluate(
        """() => {
          const s = document.querySelector('[data-testid="inv-evidence-slot"]');
          const b = document.querySelector('[data-testid="beh-panel"]');
          return !!(s && b && (s.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING));
        }"""
    )
    assert slot_before_run, (
        "excerpt slot (#inv-evidence-slot) nie je PRED kartou Run v pravom stĺpci "
        "(issue #319 krok 3: slot → Run → receipt → Feedback)"
    )


async def test_receipt_between_run_and_feedback(page, m7_seed):
    """Telo issue #319 bod 3: receipt hneď pod Run kartou a NAD Feedbackom."""
    await _open(page)
    beh = await _box(page, page.locator(BEH), "beh-panel")
    receipt = await _box(page, page.locator(RECEIPT), "receipt-panel")
    feedback = page.locator(FEEDBACK)
    assert await feedback.count() == 1, (
        "editor+ (demo) nemá Feedback panel — bez neho poradie receipt → Feedback nemožno overiť"
    )
    fb = await _box(page, feedback.first, "feedback")

    assert beh["y"] < receipt["y"], (
        f"karta Run (y={beh['y']:.0f}) musí byť NAD receipt panelom (y={receipt['y']:.0f})"
    )
    assert receipt["y"] < fb["y"], (
        f"receipt panel (y={receipt['y']:.0f}) musí byť NAD Feedbackom (y={fb['y']:.0f}) — "
        "operátor má receipt vedľa hypotéz a claimov (issue #319 bod 3)"
    )


async def test_terminal_hides_live_progress_placeholder(page, m7_seed):
    """AK 2: terminálna investigácia nevykresľuje „Live progress stream - unavailable"."""
    for inv in (INV, INV_NO_REPORT):
        await _open(page, inv)
        body = await page.locator("main").inner_text()
        assert "Live progress stream - unavailable" not in body, (
            f"[{inv}] terminálny beh stále renderuje čiarkovaný box "
            "„Live progress stream - unavailable\" — issue #319 krok 1 (balast)"
        )
        stream_placeholders = await page.locator("#invest-stream .placeholder").count()
        assert stream_placeholders == 0, (
            f"[{inv}] #invest-stream nesie {stream_placeholders} placeholder boxov "
            "(terminál nemá čo streamovať — stepper stačí)"
        )

    # disabled Stop + úprimný hint ostávajú (test_75 kontrakt), ale hint je inline
    stop = page.get_by_test_id("inv-stop")
    await stop.wait_for()
    assert not await stop.is_enabled(), "terminálny beh musí mať #inv-stop disabled"
    hint = page.get_by_test_id("inv-stop-hint")
    assert await hint.count() == 1, "chýba data-testid='inv-stop-hint' (test_75 kontrakt)"
    hint_box = await _box(page, hint, "inv-stop-hint")
    assert hint_box["height"] <= 24, (
        f"hint je vysoký {hint_box['height']:.0f} px — issue #319 krok 1 žiada malý "
        "inline <span> namiesto 60 px čiarkovaného boxu"
    )
    assert (await hint.inner_text()).strip(), "hint pre disabled Stop je prázdny"


async def test_hypothesis_split_cards(page, m7_seed):
    """AK 3: každá karta hypotézy je 2-stĺpcový grid 112 px + telo (prototyp `.hyp`)."""
    await _open(page)
    rows = page.locator(HYP_ROW)
    await rows.first.wait_for()
    total = await rows.count()
    assert total >= 2, f"seed 1225 má 2 hypotézy, DOM má {total}"

    for i in range(total):
        row = rows.nth(i)
        display = await _computed(page, row, "display")
        assert display == "grid", (
            f"hyp-row #{i} display={display!r} — AK #319 bod 3 žiada grid "
            "(2-stĺpcová split-karta, dnes plochý flex riadok)"
        )
        tracks = (await _computed(page, row, "gridTemplateColumns")).split()
        assert tracks[0] == f"{HYP_KIND_W}px", (
            f"hyp-row #{i} prvý stĺpec = {tracks[0]!r}, prototyp v1.2 žiada "
            f"{HYP_KIND_W}px farebný ľavý stĺpec"
        )
        assert await row.locator(HYP_KIND).count() == 1, f"hyp-row #{i} nemá .hyp-kind"
        assert await row.locator(HYP_BODY).count() == 1, f"hyp-row #{i} nemá .hyp-body"
        kind = row.locator(HYP_KIND)
        border = await _computed(page, kind, "borderRightWidth")
        assert border == "1px", (
            f"hyp-row #{i} .hyp-kind border-right={border!r} — prototyp oddeľuje "
            "ľavý stĺpec 1 px čiarou"
        )

    unproven = await _token_color(page, "--unproven")
    dep_ok = await _token_color(page, "--dep-ok")
    survivor = page.locator(f'{HYP_ROW}[data-hyp-kind="survivor"] {HYP_KIND}').first
    eliminated = page.locator(f'{HYP_ROW}[data-hyp-kind="eliminated"] {HYP_KIND}').first
    assert await survivor.count() == 1, "seed nemá survivor kartu"
    assert await eliminated.count() == 1, "seed nemá eliminated kartu"
    assert await _computed(page, survivor, "color") == unproven, (
        "survivor split-karta nemá farbu `--unproven` (zlatý △ stĺpec, prototyp v1.2)"
    )
    assert await _computed(page, eliminated, "color") == dep_ok, (
        "eliminated split-karta nemá farbu `--dep-ok` (zelený ✓ stĺpec, prototyp v1.2)"
    )


async def test_banner_stepper_layout_above_fold(page, m7_seed):
    """AK 4: banner + stepper + začiatok `.inv-layout` nad ohybom (layout y < 360)."""
    await _open(page)
    banner = await _box(page, page.locator(BANNER), "inv-banner")
    stepper = await _box(page, page.locator(STEPPER), "inv-stepper")
    layout = await _box(page, page.locator(LAYOUT), "inv-layout")

    assert banner["y"] < stepper["y"], "stepper je NAD bannerom — verdikt musí byť prvý"
    assert stepper["y"] < layout["y"], "stepper je POD obsahom — patrí hore pod banner"
    assert layout["y"] < LAYOUT_TOP_MAX, (
        f".inv-layout začína na y={layout['y']:.0f} px > {LAYOUT_TOP_MAX} px — AK #319 "
        "bod 4 (dnes h1 28 px + placeholder + stop box tlačia obsah pod ohyb)"
    )
    assert layout["y"] + 60 < VIEWPORT["height"], (
        f".inv-layout začína na y={layout['y']:.0f} px — prvý panel musí byť viditeľný bez skrolovania"
    )


async def test_banner_is_noc_panel(page, m7_seed):
    """Telo issue #319 bod 4: banner = 1 px panel, 17 px mono verdikt, metriky vpravo."""
    await _open(page)
    banner = page.locator(BANNER)
    assert await _computed(page, banner, "borderLeftWidth") == "1px", (
        "inv-banner má hrubý stavový pruh — issue #319 bod 4 žiada jemný 1 px border"
    )

    chip = page.get_by_test_id("inv-verdict-chip")
    chip_bg = await _computed(page, chip, "backgroundColor")
    assert chip_bg in ("rgba(0, 0, 0, 0)", "transparent"), (
        f"verdict chip má plnú farebnú výplň ({chip_bg}) — NOC štýl je farebný TEXT, "
        "nie krikľavá škatuľa (issue #319 bod 4)"
    )
    assert await _computed(page, chip, "fontSize") == "17px", (
        "verdict chip nemá 17 px mono veľkosť (prototyp v1.2 `.inv-banner .big`)"
    )
    font = (await _computed(page, chip, "fontFamily")).lower()
    assert "mono" in font or "courier" in font, f"verdict chip nemá monospace font: {font!r}"
    assert await _computed(page, chip, "color") == await _token_color(page, "--proven"), (
        "PROVEN verdikt nemá farbu `--proven` (zelený text v paneli)"
    )

    metrics = page.locator(".inv-banner-metrics")
    assert await metrics.count() == 1, (
        "banner nemá pravo-zarovnané metriky `.inv-banner-metrics` (tokens · calls · duration)"
    )
    banner_box = await _box(page, banner, "inv-banner")
    metrics_box = await _box(page, metrics, "inv-banner-metrics")
    assert metrics_box["x"] > banner_box["x"] + banner_box["width"] / 2, (
        "metriky nie sú v pravej polovici banneru (margin-left: auto)"
    )
    assert (await metrics.inner_text()).strip(), "metriky banneru sú prázdne"

    bullets = page.get_by_test_id("inv-badge")
    assert await bullets.count() == 1, "banner nemá procesný stav badge (druhá os)"

    # stepper = ohraničené mono čipy (prototyp `.panel.stepper` + `.step`)
    done = page.locator(".inv-bar .step--done").first
    assert await done.count() == 1, "stepper nemá done krok"
    assert await _computed(page, done, "borderTopWidth") == "1px", (
        "stepper krok nemá ohraničený čip (1 px border, issue #319 bod 4)"
    )
    assert await _computed(page, done, "borderRadius") == "3px", (
        "stepper krok nemá radius 3 px (prototyp `.step`)"
    )
    assert await _computed(page, done, "color") == await _token_color(page, "--proven"), (
        "done krok nemá farbu `--proven` (issue #319 bod 4)"
    )
    done_font = (await _computed(page, done, "fontFamily")).lower()
    assert "mono" in done_font or "courier" in done_font, (
        f"stepper krok nemá mono font: {done_font!r}"
    )

    fill = page.locator(".budget-bar-fill").first
    assert await fill.count() == 1, "Run panel nemá .budget-bar-fill"
    assert await _computed(page, fill, "backgroundColor") == await _token_color(page, "--teal"), (
        "budget bar nie je `--teal` (issue #319 bod 4: modrý bar → teal)"
    )


async def test_duplicate_sections_folded_away(page, m7_seed):
    """Telo issue #319 bod 1-2: invest-header len raz (zbalený), verdict dl bez duplicít."""
    await _open(page)
    assert await page.locator(f"{MAIN} section.invest-header").count() == 0, (
        "`.inv-main` stále nesie 13-riadkový `section.invest-header` — patrí do "
        "zbaleného `<details class=\"panel raw-meta\">` v pravom stĺpci (issue #319 bod 2)"
    )
    meta = page.locator(f"{SIDE} {RAW_META}")
    assert await meta.count() == 1, (
        "pravý stĺpec nemá zbalený `<details class=\"raw-meta\">` s run metadata"
    )
    assert await meta.locator("section.invest-header").count() == 1, (
        "raw-meta details neobsahuje pôvodnú `section.invest-header` (13 riadkov)"
    )
    assert not await meta.evaluate("el => el.open"), (
        "raw-meta details je otvorený — run metadata sú sekundárne, majú byť zbalené"
    )

    # verdict dl už neopakuje Root cause / Verifier verdict z banneru
    dt_texts = await page.locator(f"{VERDICT} dl.kv dt").all_inner_texts()
    assert [t.strip() for t in dt_texts] == ["Verdict reason"], (
        f"`section.verdict` dl nesie {dt_texts!r} — Root cause/Verifier verdict "
        "duplikujú banner (issue #319 bod 2)"
    )
    assert (await page.locator(f"{VERDICT} .report").count()) == 1, (
        "`section.verdict` nemá markdown report"
    )
    panel_head = await page.locator(f"{VERDICT} .panel-h .t").inner_text()
    assert "root cause" in panel_head.lower(), (
        f"report panel nemá panel-h „Root cause & report\": {panel_head!r}"
    )
    # warning bannery ostávajú (žiadny z nich v seede, ale kontajner existuje)
    assert "root cause" in (await page.locator(VERDICT).inner_text()).lower()


async def test_main_column_section_order(page, m7_seed):
    """Issue #319 krok 3: ľavý stĺpec = Report → Hypotheses → Claims (→ Memory)."""
    await _open(page)
    report = await _box(page, page.locator(VERDICT), "verdict")
    hyps = await _box(page, page.locator("section.hypotheses"), "hypotheses")
    claims = await _box(page, page.locator('[data-testid="claims-section"]'), "claims")
    assert report["y"] < hyps["y"], "Hypotheses sú NAD reportom (poradie zo issue #319)"
    assert hyps["y"] < claims["y"], "Claims sú NAD hypotézami (poradie zo issue #319)"

    for name, loc in (("hypotheses", "section.hypotheses"), ("claims", ".claims")):
        bg = await _computed(page, page.locator(loc).first, "backgroundColor")
        assert bg not in ("rgba(0, 0, 0, 0)", "transparent"), (
            f"{name} nie je v `.panel` ráme (priehľadné pozadie namiesto --surface)"
        )


async def test_page_height_within_target(page, m7_seed):
    """Telo issue #319 cieľ: 2236 px → ~1050-1300 px (tvrdý strop testu 1400 px)."""
    await _open(page)
    height = await page.evaluate("document.documentElement.scrollHeight")
    assert height >= 700, f"stránka je vysoká {height} px — podozrenie na nevykreslený obsah"
    assert height <= SCROLL_TARGET_MAX, (
        f"stránka je vysoká {height} px > {SCROLL_TARGET_MAX} px — issue #319 cieľ "
        "~1050-1300 px (dnes 2236 px duplicitami a terminálovým balastom)"
    )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #319/UI-24: TDD RED — geometrické AK1-4 + telo issue (dedup invest-header,
#  verdict dl bez Root cause/Verifier verdict duplicít, NOC banner 1 px + 17 px mono
#  verdikt + metriky vpravo, ohraničené stepper čipy, 112 px split-karty hypotéz,
#  receipt v pravom stĺpci nad Feedbackom, výška stránky <= 1400 px).
#  Selektory = data-testid + verbatim triedy z issue textu; žiadne text selectory.)
