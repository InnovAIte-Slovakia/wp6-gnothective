"""Shell v1.2 — 4-tab navigácia, health header, pravdivý review počet (issue #289).

Akceptačné kritériá issue #289 (vlna F1, 4/5):
  (a) text `nav-review-count` == COUNT(*) z DB (`review_queue WHERE
      status='pending'`) — seed ich má 30, takže capnutý zoznam (10/100) by
      test zhodený; hodnota je teda dátová, nie konštantná.
  (b) nav obsahuje PRÁVE 4 taby (Prehľad · Problémy · Review · Správa).
  (c) každý deps chip v health headeri nesie `title` AJ viditeľný textový názov
      (farba nie je jediný nositeľ stavu — WCAG 1.4.1).

Selektory: VÝHRADNE `data-testid` (shell markup ich nesie od issue #289) —
žiadne CSS triedy ani textové selektory, aby test nekrehkol pri vizuálnych
zmenách. Dáta: `m7_seed` fixture (conftest, idempotentný) + `db_count`.
"""
from conftest import BASE, db_count

PENDING_SQL = "SELECT count(*) FROM review_queue WHERE status = 'pending'"

TABS = ("nav-prehlad", "nav-problemy", "nav-review", "nav-sprava")


async def test_shell_nav_has_exactly_four_tabs(page):
    """(b) nav = práve 4 taby; staré odkazy Kvalita/Admin v nav nie sú."""
    await page.goto(BASE + "/")
    await page.wait_for_load_state("networkidle")

    tabs = page.locator("nav a[data-testid^='nav-']")
    count = await tabs.count()
    assert count == 4, f"nav má mať práve 4 taby (Overview·Problems·Review·Admin), got {count}"
    for testid in TABS:
        assert await page.locator(f"nav a[data-testid='{testid}']").count() == 1, (
            f"tab {testid} chýba"
        )
    # staré nav položky (mimo 4 tabov) — routy ostávajú funkčné, UI-18 rieši redirect
    for banned in ("nav-kvalita", "nav-admin", "nav-config", "nav-dashboard"):
        assert await page.locator(f"[data-testid='{banned}']").count() == 0, (
            f"zakázaný nav tab {banned} (shell v1.2 má 4 taby)"
        )


async def test_shell_review_count_is_true_db_count(page, m7_seed):
    """(a) badge = pravdivý COUNT(*) pending bodov fronty (seed: 30, nie 10)."""
    expected = db_count(PENDING_SQL)
    assert expected == m7_seed["counts"]["review_pending"], (
        "seed a DB sa rozchádzajú — fixture nie je idempotentná?"
    )

    await page.goto(BASE + "/")
    await page.wait_for_load_state("networkidle")

    badge = page.locator("[data-testid='nav-review-count']")
    assert await badge.count() == 1, "nav-review-count badge chýba v tabe Review"
    text = (await badge.inner_text()).strip()
    assert text.isdigit(), f"badge má byť číslo, got {text!r}"
    assert int(text) == expected, (
        f"nav-review-count = {text}, DB COUNT(*) = {expected} — badge klame "
        f"(capnutý zoznam alebo konštanta)"
    )


async def test_shell_deps_glyph_has_title_and_text(page):
    """(c) každý deps chip: title "<dep>: <stav>" + viditeľný text + glyf ● ◐ ○."""
    await page.goto(BASE + "/")
    await page.wait_for_load_state("networkidle")

    chips = page.locator(".health-chip [data-health-dep]")
    n = await chips.count()
    assert n >= 1, "health header nemá žiadny deps chip"

    glyphs = {"●", "◐", "○"}
    for i in range(n):
        chip = chips.nth(i)
        dep = await chip.get_attribute("data-health-dep")
        title = await chip.get_attribute("title") or ""
        text = (await chip.inner_text()).strip()
        assert title.startswith(dep + ": "), f"chip {dep}: title = {title!r} (chýba '<dep>: <stav>')"
        # case-insensitive: UI text je verzálkový (CSS uppercase), dep názov je lowercase
        assert dep.lower() in text.lower(), (
            f"chip {dep}: viditeľný text = {text!r} (chýba názov závislosti)"
        )
        assert any(g in text for g in glyphs), f"chip {dep}: chýba glyf ● ◐ ○ v texte {text!r}"


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #289/UI-4: shell v1.2 AK — 4 taby bez starých odkazov, pravdivý review
# počet z COUNT(*) (seed 30) namiesto capnutého zoznamu, deps chip title + text +
# glyf; selektory len data-testid, dáta z m7_seed + db_count)
# Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (issue #312: EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
