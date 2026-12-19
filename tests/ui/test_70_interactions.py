"""Interakcie testy (P3, chain #129): keyboard shortcuts, cheatsheet,
copy-to-clipboard, toasty.

Shortcuts (app.js): g d → dashboard, g p → problems, j/k → row focus,
i → investigate focused, a → row menu, ? → cheatsheet dialog. Cheatsheet je
od issue #298/UI-13 PER OBRAZOVKA (renderuje sa z registra + filtra
`<body data-screen>`): globálne skratky na každej obrazovke, `j / k`, `i`, `a`
len na Problémoch, review-only `z`/`p`/`⇧+a…` len na /review-queue.
"""

from conftest import BASE


async def test_shortcut_gd_navigates_dashboard(page):
    """g → d naviguje na Dashboard (/)."""
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table")
    await page.keyboard.press("g")
    await page.keyboard.press("d")
    await page.wait_for_url("**/", timeout=5000)
    assert page.url.endswith("/"), f"gd nedošlo na /, ale na {page.url}"


async def test_shortcut_gp_navigates_problems(page):
    """g → p naviguje na Problems."""
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")
    await page.keyboard.press("g")
    await page.keyboard.press("p")
    await page.wait_for_url("**/problems", timeout=5000)
    assert "/problems" in page.url


async def _cheatsheet_cells(page):
    """Prvý stĺpec (Keys) vykreslených riadkov kbdhelp — obsah = register (D5)."""
    dlg = page.get_by_test_id("kbdhelp-dialog")
    await page.wait_for_timeout(300)
    assert await dlg.evaluate("d => d.open") is True, "? neotvoril kbdhelp"
    return [(c or "").strip() for c in await dlg.locator("td:first-child").all_text_contents()]


async def test_cheatsheet_dialog_toggle(page):
    """? otvorí cheatsheet <dialog> s PER-SCREEN obsahom, Esc zavrie.

    Issue #298 krok 9 + D5: kbdhelp generovaný z registra filtruje obrazovku
    (`<body data-screen>`), preto sa globálne skratky overujú na Prehľade,
    problems-scope na /problems a review-only na /review-queue; negatívny
    dôkaz (Prehľad NEinzeruje `z`) ostáva, aby sa review-only scope nerozšíril.
    """
    dlg = page.get_by_test_id("kbdhelp-dialog")

    # (1) Prehľad: globálne áno; problems/review-scope NIE (negatívny dôkaz)
    await page.goto(BASE + "/")
    await page.wait_for_selector("nav")
    await page.keyboard.press("?")
    cells = await _cheatsheet_cells(page)
    joined = " ".join(cells)
    for chord in ("g d", "g p", "?"):
        assert chord in cells or chord in joined, (
            f"cheatsheet neobsahuje globálnu skratku '{chord}'; bunky={cells}"
        )
    assert "j / k" not in cells, f"Prehľad inzeruje problems-scope j/k; bunky={cells}"
    assert "i" not in cells, f"Prehľad inzeruje problems-scope i; bunky={cells}"
    assert "z" not in cells, f"Prehľad inzeruje review-only z; bunky={cells}"
    assert "p" not in cells, f"Prehľad inzeruje review-only p; bunky={cells}"
    await page.keyboard.press("Escape")
    await page.wait_for_timeout(200)
    assert await dlg.evaluate("d => d.open") is False

    # (2) Problémy: j/k, i, a patria sem (per-screen rows)
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table tbody tr")
    await page.keyboard.press("?")
    cells = await _cheatsheet_cells(page)
    for chord in ("j / k", "i", "a"):
        assert chord in cells, f"cheatsheet na Problémoch neobsahuje '{chord}'; bunky={cells}"
    await page.keyboard.press("Escape")

    # (3) Review queue: z, p a Shift kombinácie (scope reviewqueue)
    await page.goto(BASE + "/review-queue")
    await page.wait_for_selector('[data-testid="review-focus-card"]')
    await page.keyboard.press("?")
    cells = await _cheatsheet_cells(page)
    for chord in ("z", "p"):
        assert chord in cells, f"cheatsheet review neobsahuje '{chord}'; bunky={cells}"
    joined = " ".join(cells)
    for combo in ("⇧+a", "⇧+d", "⇧+r", "⇧+u"):
        assert combo in joined, f"cheatsheet review neobsahuje '{combo}'; bunky={cells}"
    await page.keyboard.press("Escape")


async def test_shortcuts_hint_button_in_footer(page):
    """Footer ? button otvára cheatsheet (klik, nielen klávesa)."""
    await page.goto(BASE + "/")
    await page.locator("footer button[data-open-cheatsheet]").click()
    dlg = page.locator("#cheatsheet")
    await page.wait_for_timeout(300)
    assert await dlg.evaluate("d => d.open") is True
    await page.keyboard.press("Escape")


async def test_toast_dismiss_button(page):
    """Toast má Dismiss (×) button (ověřeno na investigate idempotencii)."""
    await page.goto(BASE + "/problems")
    menu = page.locator("details.row-menu").first
    await menu.locator("summary").click()
    await menu.locator("button:has-text('Investigate')").click()
    await page.wait_for_timeout(1200)
    toast = page.locator("#toast-stack .toast").first
    assert await toast.count() == 1
    btn = toast.locator(".toast-dismiss, button:has-text('×')")
    assert await btn.count() == 1
    await btn.click()
    await page.wait_for_timeout(300)
    assert await page.locator("#toast-stack .toast").count() == 0


async def test_row_focus_jk(page):
    """j/k prepína focus medzi riadkami (demo má 1 riadok → focus stay,
    overíme že riadok dostane tabindex/focus)."""
    await page.goto(BASE + "/problems")
    await page.wait_for_selector("main table tbody tr")
    row = page.locator("main table tbody tr").first
    await row.click()
    await page.keyboard.press("j")
    focused = await page.evaluate("document.activeElement.tagName")
    assert focused == "TR", f"j/k focus nefunguje (active={focused})"


async def test_copy_to_clipboard_fallback(page):
    """Copy-to-clipboard prvky existujú (IDs); v headless bez oprávnení
    overujeme aspoň prítomnosť copy tlačidla/copyable prvku."""
    await page.goto(BASE + "/")
    copyables = page.locator("[data-copy], .copy-btn, [class*=copy]")
    # investigation detail má copy ID — skúsme detail
    await page.goto(BASE + "/problems")
    link = page.locator("main table tbody a:has-text('detail')").first
    await link.click()
    n = await page.locator("[data-copy], .copy-btn, [class*=copy], button[title*=copy i]").count()
    assert n >= 1, "žiadny copy-to-clipboard prvok na problem detail"


# Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3

# Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
# (issue #298/UI-13: test_cheatsheet_dialog_toggle — kbdhelp je per obrazovka
# (render z registra + filter <body data-screen>), preto sa „j / k", „i", „a"
# overujú na /problems (nie na Prehľade) a pribudol review-scope blok
# (z, p, ⇧+a/d/r/u) + negatívny dôkaz, že Prehľad review-only z/p neinzeruje;
# helper _cheatsheet_cells drží jeden zdroj pravdy pre čítanie buniek. Žiadny
# test sa nemazal — pôvodný content assert je nahradený silnejším per-screen.)
