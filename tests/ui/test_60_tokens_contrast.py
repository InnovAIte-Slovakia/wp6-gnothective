"""Tokeny rev. 2 — WCAG AA kontrast z reálneho renderu (issue #286 UI-1, vlna F1).

Overuje dve veci, ktoré Go test (internal/api/gui_theme_test.go,
TestThemeTokensRev2ContrastAA) overiť nemôže:

1. `app.css` sa naozaj dostal do prehliadača (nie len do embed FS) a tokeny
   rev. 2 sú čitateľné cez `getComputedStyle(document.documentElement)`.
2. Light override naozaj prepne tie isté tokeny (kaskáda `[data-theme="light"]`
   vyhrá nad `:root`) — riziko issue #286 „light režim stratí kontrast".

Kontrast sa počíta WCAG 2.1 relative-luminance vzorcom v Pythone (rovnaký
vzorec ako Go test; prah 4,5:1 pre text).

POZN. (issue text): testy v tests/ui sa spúšťajú LOKÁLNE — žiadny z CI jobov
nepúšťa pytest/playwright. CI-binding dôkaz AA je preto Go test; tento súbor
je browser-level poistka proti regresii kaskády.
"""
import pytest

AA = 4.5
TEXT_TOKENS = ("--tx", "--tx2", "--tx3", "--p1", "--proven", "--unproven")
THEMES = ("dark", "light")

_READ_VARS = """(names) => {
  const cs = getComputedStyle(document.documentElement);
  const out = {};
  for (const n of names) out[n] = cs.getPropertyValue(n).trim();
  return out;
}"""


async def _vars(page, names):
    return await page.evaluate(_READ_VARS, list(names))


def _channel(c):
    c = c / 255.0
    return c / 12.92 if c <= 0.04045 else ((c + 0.055) / 1.055) ** 2.4


def _luminance(value):
    """Relatívna luminancia (WCAG 2.1). Akceptuje #rgb/#rrggbb aj rgb()/rgba()."""
    v = value.strip()
    if not v:
        raise AssertionError("prázdna hodnota tokenu")
    if v.startswith("#"):
        h = v[1:]
        if len(h) == 3:
            h = "".join(ch * 2 for ch in h)
        r, g, b = (int(h[i:i + 2], 16) for i in (0, 2, 4))
    elif v.startswith("rgb"):
        body = v[v.index("(") + 1:v.rindex(")")].replace("/", ",")
        parts = [p for p in body.replace(" ", "").split(",") if p]
        r, g, b = (float(parts[i]) for i in range(3))
    else:
        raise AssertionError(f"neznámy formát farby: {v!r}")
    return 0.2126 * _channel(r) + 0.7152 * _channel(g) + 0.0722 * _channel(b)


def _contrast(fg, bg):
    a, b = _luminance(fg), _luminance(bg)
    hi, lo = max(a, b), min(a, b)
    return (hi + 0.05) / (lo + 0.05)


@pytest.mark.parametrize("theme", THEMES)
async def test_tokens_rev2_contrast_aa(page, theme):
    """--tx/--tx2/--tx3/--p1/--proven/--unproven voči --bg ≥ 4,5:1 (dark aj light)."""
    await page.evaluate("(t) => { document.documentElement.dataset.theme = t; }", theme)
    vals = await _vars(page, TEXT_TOKENS + ("--bg",))

    missing = [n for n in TEXT_TOKENS + ("--bg",) if not vals.get(n)]
    assert not missing, f"{theme}: tokeny chýbajú v computed style: {missing}"

    fails = []
    for name in TEXT_TOKENS:
        ratio = _contrast(vals[name], vals["--bg"])
        if ratio < AA:
            fails.append(f"{name} {vals[name]} na --bg {vals['--bg']} = {ratio:.3f}:1")
    assert not fails, f"{theme}: pod AA {AA}:1 → " + "; ".join(fails)


async def test_tokens_rev2_light_override_flips_values(page):
    """Light override musí naozaj zmeniť tokeny (nie zdediť dark hodnoty).

    Ak by light blok chýbal alebo používal starý namespace, computed style by
    po prepnutí ostal rovnaký a kontrastný test vyššie by testoval dark dvakrát.
    """
    await page.evaluate("() => { document.documentElement.dataset.theme = 'dark'; }")
    dark = await _vars(page, ("--bg", "--tx", "--proven"))
    await page.evaluate("() => { document.documentElement.dataset.theme = 'light'; }")
    light = await _vars(page, ("--bg", "--tx", "--proven"))

    for name in ("--bg", "--tx", "--proven"):
        assert dark[name].lower() != light[name].lower(), (
            f"{name} sa po prepnutí na light nezmenil ({dark[name]!r}) — "
            "light override token neprepol"
        )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
