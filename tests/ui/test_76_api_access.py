"""API access view (issue #338, variant 1).

Kontrakt: prihlásený používateľ (viewer+) nájde v UI viditeľnú cestu k tokenu —
nav tab „API" a obrazovku `/api-access` s krok-za-krokom návodom
(Keycloak client_credentials), copy-to-clipboard tlačidlami a server-side
odvodeným token endpointom. UI token NEVYDÁVA ani NEZOBRAZUJE (variant 1);
gnothective nemá vlastné API kľúče (docs/02 §2.7.4:556).

Live stack predpokladá namontovaný auth (issuer neprázdny) — rovnaká podmienka
ako existujúce login testy. Bez auth by bol view aj nav odkaz skrytý (Go test
`TestGUIAPIAccess_IssuerEmptyHidden` to kryje bez prehliadača).
"""
from conftest import BASE

SECTION = '[data-testid="api-access"]'
NAV = '[data-testid="nav-api-access"]'
TOKEN_URL = '[data-testid="api-access-token-url"]'
COPY_TOKEN = '[data-testid="api-access-copy-token"]'
COPY_CURL = '[data-testid="api-access-copy-curl"]'


async def test_api_access_view_has_guide_and_copy(page):
    await page.goto(BASE + "/api-access")
    await page.wait_for_selector(SECTION, timeout=20000)

    # token endpoint je server-side odvodený z mounted issuera (nie hardcoded)
    token_url = (await page.text_content(TOKEN_URL) or "").strip()
    assert token_url.endswith("/protocol/openid-connect/token"), token_url
    assert token_url.startswith("http"), token_url

    # návod + copy-to-clipboard akcie (app.js [data-copy] delegácia)
    assert await page.is_visible(COPY_TOKEN)
    assert await page.is_visible(COPY_CURL)
    assert (await page.get_attribute(COPY_CURL, "data-copy") or "").find(
        "Authorization: Bearer $TOKEN"
    ) >= 0

    # žiadny reveal session tokenu — variant 1
    body = await page.text_content("body") or ""
    assert "session token" not in body.lower()


async def test_api_access_nav_link_visible(page):
    await page.goto(BASE + "/api-access")
    await page.wait_for_selector(NAV, timeout=20000)
    assert await page.is_visible(NAV)
    assert (await page.get_attribute(NAV, "href")) == "/api-access"


# Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
