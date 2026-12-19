-- arbitration — revert migrácie 000037 (S-M2 item 4).
-- Rollback = drop tabuľky: nová DDL je jediná schémová zmena (žiadne ALTERy
-- existujúcich tabuliek — rovnaká úvaha ako 000022/000024/000036).
-- Dátová poznámka: `arbitration.json` fixture ostáva nedotknutý, takže beh
-- arbitráže je po down čitateľný z fixture; stráca sa len DB stopa
-- (kedy/kým/akým modelom) a možnosť porovnať behy dotazom.
DROP TABLE IF EXISTS arbitration;
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
