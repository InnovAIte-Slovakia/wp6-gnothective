"""Vizuálna parita shellu s prototypom v1.2 — NOC dizajn systém (issue #315/UI-20).

Vlna Wave-1 (#315 je základ pre #316–#320). Referencia parity je ZAMRZNUTÝ
artefakt `docs/ux/prototyp-v1.2.html` (read-only, sonar-excluded) — test
nekontroluje pixel-diff, ale štrukturálne invarianty dizajn systému, ktoré sa
dajú mechanicky prečítať z computed style:

AK #315 (verbatim, viewport 1440×900):
  1. `header.topbar` výška 48 px (±2 px); `.topbar .brand` monospace + `--teal`.
  2. `.topbar-tabs .tab` textTransform "uppercase", monospace, fontSize ≤ 12 px.
  3. `main` horizontálny AJ vertikálny padding ≤ 16 px.
  4. `.badge.b-proven` borderRadius ≤ 4 px (nie 999 px pilulka), monospace.
  5. Štandardný `.btn` backgroundColor != plná výplň `rgb(45, 212, 191)`.

Test pokrýva dark AJ light tému (AK6): parametrizované `theme` — computed style
sa čítal po prepnutí `documentElement.dataset.theme`, rovnako ako
test_60_tokens_contrast (server-side prepnutie cez dropdown je vec test_10;
tu ide o kaskádu, nie o cookie).

Prečo PROBE elementy (AC4/AC5): `.badge.b-proven` a holý `.btn` sa na obrazovke
nemusia vyskytovať (badge je verdikt, `.btn` má v shelli vždy variant
`.btn-ghost`). Probe vloží element s danými triedami do `main`, prečíta computed
style a hneď ho odstráni — testuje teda PRESNE tú kaskádu, ktorú issue #315
označuje za príčinu (`.badge` base pravidlo deklarované AŽ za `.badge.b-*`
injektovalo 999 px radius + sans font; `.btn` plná teal výplň = SaaS pill).
"""
import pytest

from conftest import BASE

VIEWPORT = {"width": 1440, "height": 900}
THEMES = ("dark", "light")

# --teal z prototypu v1.2 (dark) — "plná výplň" z AK5; light má inú hodnotu,
# preto sa porovnáva aj proti reálne vyhodnotenému tokenu (pozri _token).
TEAL_DARK_RGB = "rgb(45, 212, 191)"

_PROBE = """([tag, cls, props]) => {
  const host = document.querySelector('main') || document.body;
  const el = document.createElement(tag);
  el.className = cls;
  el.textContent = 'x';
  host.appendChild(el);
  const cs = getComputedStyle(el);
  const out = {};
  for (const p of props) out[p] = cs[p];
  el.remove();
  return out;
}"""

_TOKEN = """(name) => {
  const el = document.createElement('span');
  el.style.color = 'var(' + name + ')';
  document.body.appendChild(el);
  const value = getComputedStyle(el).color;
  el.remove();
  return value;
}"""


def _px(value):
    """'48px' → 48.0 (computed style vráti px pri týchto vlastnostiach)."""
    assert value.endswith("px"), f"očakávaná px hodnota, got {value!r}"
    return float(value[:-2])


async def _open(page, theme, path="/"):
    """Prihlásená stránka @1440×900 v danej téme (dataset switch ako test_60)."""
    await page.set_viewport_size(VIEWPORT)
    await page.goto(BASE + path)
    await page.wait_for_load_state("networkidle")
    await page.evaluate("(t) => { document.documentElement.dataset.theme = t; }", theme)
    assert (await page.locator("html").get_attribute("data-theme")) == theme


async def _probe(page, tag, cls, props):
    return await page.evaluate(_PROBE, [tag, cls, list(props)])


async def _token(page, name):
    """Token → computed rgb (rovnaký formát, aký vracia getComputedStyle.color)."""
    return await page.evaluate(_TOKEN, name)


@pytest.mark.parametrize("theme", THEMES)
async def test_topbar_height_and_brand_mono_teal(page, theme):
    """AK1 — 48 px lišta (±2) + brand monospace v --teal farbe."""
    await _open(page, theme)

    height = _px(await page.evaluate(
        "() => getComputedStyle(document.querySelector('header.topbar')).height"))
    assert abs(height - 48) <= 2, (
        f"{theme}: header.topbar má {height}px, prototyp v1.2 má 48px (±2)"
    )

    brand = await page.evaluate(
        """() => {
             const cs = getComputedStyle(document.querySelector('.topbar .brand'));
             return {fontFamily: cs.fontFamily, color: cs.color};
           }""")
    assert "mono" in brand["fontFamily"].lower(), (
        f"{theme}: brand fontFamily = {brand['fontFamily']!r} — prototyp má mono"
    )
    teal = await _token(page, "--teal")
    assert brand["color"] == teal, (
        f"{theme}: brand color = {brand['color']!r}, --teal = {teal!r}"
    )


@pytest.mark.parametrize("theme", THEMES)
async def test_topbar_tabs_uppercase_mono_small(page, theme):
    """AK2 — taby: uppercase, monospace, ≤ 12 px (nie 13 px sans podčiarknuté)."""
    await _open(page, theme)

    tab = await page.evaluate(
        """() => {
             const el = document.querySelector('.topbar-tabs .tab');
             if (!el) return null;
             const cs = getComputedStyle(el);
             return {textTransform: cs.textTransform,
                     fontFamily: cs.fontFamily, fontSize: cs.fontSize};
           }""")
    assert tab is not None, f"{theme}: .topbar-tabs .tab chýba v shelli"
    assert tab["textTransform"] == "uppercase", (
        f"{theme}: tab textTransform = {tab['textTransform']!r}, prototyp má uppercase"
    )
    assert "mono" in tab["fontFamily"].lower(), (
        f"{theme}: tab fontFamily = {tab['fontFamily']!r} — prototyp má mono"
    )
    size = _px(tab["fontSize"])
    assert size <= 12, f"{theme}: tab fontSize = {size}px, AK žiada ≤ 12px"


@pytest.mark.parametrize("theme", THEMES)
async def test_main_padding_dense(page, theme):
    """AK3 — main padding ≤ 16 px v OBoch osiach (hustota NOC: 32 px → 16 px)."""
    await _open(page, theme)

    pad = await page.evaluate(
        """() => {
             const cs = getComputedStyle(document.querySelector('main'));
             return {top: cs.paddingTop, right: cs.paddingRight,
                     bottom: cs.paddingBottom, left: cs.paddingLeft};
           }""")
    over = {k: v for k, v in pad.items() if _px(v) > 16}
    assert not over, (
        f"{theme}: main padding > 16px → {over} (prototyp v1.2: var(--sp-4) = 16px)"
    )


@pytest.mark.parametrize("theme", THEMES)
async def test_badge_base_is_tag_not_pill(page, theme):
    """AK4 — `.badge.b-proven`: radius ≤ 4 px + mono (base .badge nesmie vyhrať).

    Príčina v issue #315: base `.badge` pravidlo bolo deklarované AŽ za
    `.badge.b-*`, takže do variantov injektovalo `--radius-full` (999 px
    pilulku) a sans font. Probe element testuje presne túto kaskádu.
    """
    await _open(page, theme)

    badge = await _probe(page, "span", "badge b-proven",
                         ("borderRadius", "fontFamily"))
    radius = _px(badge["borderRadius"])
    assert radius <= 4, (
        f"{theme}: .badge.b-proven borderRadius = {radius}px — pilulka (999px), "
        f"prototyp v1.2 má 3px tag"
    )
    assert "mono" in badge["fontFamily"].lower(), (
        f"{theme}: .badge.b-proven fontFamily = {badge['fontFamily']!r} — prototyp má mono"
    )


@pytest.mark.parametrize("theme", THEMES)
async def test_btn_is_outlined_not_teal_fill(page, theme):
    """AK5 — štandardný `.btn` NIE je plná teal výplň (dark NOC outlined)."""
    await _open(page, theme)

    btn = await _probe(page, "button", "btn", ("backgroundColor",))
    bg = btn["backgroundColor"]
    teal = await _token(page, "--teal")
    assert bg != TEAL_DARK_RGB, (
        f"{theme}: .btn backgroundColor = {bg} — plná teal výplň (SaaS pill); "
        f"prototyp v1.2 má outlined (--elev bg + --border-strong rám)"
    )
    assert bg != teal, (
        f"{theme}: .btn backgroundColor = {bg} == --teal {teal} — plná akcentová "
        f"výplň; NOC outlined žiada elev povrch"
    )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
# (issue #315/UI-20 Wave-1: test_96 — mechanická poistka vizuálnej parity shellu
# s prototypom v1.2 (AK1 topbar 48px + mono teal brand, AK2 uppercase mono taby
# ≤12px, AK3 main padding ≤16px, AK4 .badge.b-proven ≤4px radius + mono (kaskádová
# kolízia base .badge), AK5 .btn bez plnej teal výplne); 1440×900, dark + light;
# probe elementy pre triedy, ktoré sa na obrazovke nemusia vyskytovať)
