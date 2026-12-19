-- review_queue — revert migrácie 000036 (S1).
-- Rollback = drop tabuľky: nová DDL je jediná schémová zmena S1 (žiadne ALTERy
-- existujúcich tabuliek — rovnaká úvaha ako 000022/000024).
-- Dátová poznámka: review rozhodnutia (kto/kedy/prečo, EU AI Act Art. 14 stopa)
-- sa reverzom strácajú; report.json ostáva nedotknutý, takže sporné PROVEN
-- a cenné nálezy sú po down čitateľné z reportu, ale bez review histórie.
DROP TABLE IF EXISTS review_queue;
-- Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
