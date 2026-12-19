-- notification_outbox: termínálny dead-letter stav (D2).
--
-- PREČO stav + stĺpec a NIE nová tabuľka: fronta doručenia už nesie celý
-- životný cyklus riadku (state, attempts, last_error, next_attempt_at) a
-- dead-letter je TERMINÁLNY STAV TOHO ISTÉHO riadku — nová tabuľka by
-- znamenala druhú kópiu obsahu správy a otázku „kde je pravda" pri requeue.
-- Preto rozširujeme CHECK množinu stavov (rovnaká úvaha ako 000018 dead_letter
-- pre investigácie, ale tu ide o stav riadku, nie novú entitu).
--
-- PREČO dead_letter a nie existujúci failed: `failed` = TRVALÁ chyba
-- (5xx / neplatný príjemca, D4) — retry nemá zmysel. `dead_letter` = DOČASNÁ
-- chyba, ktorá neprestala ani po N pokusoch (SMTP down celý beh, nález)
-- — operátor musí zasiahnuť (SMTP heal + manuálne rozhodnutie). Dva odlišné
-- prevádzkové príbehy nesmú splývať v jednom stave.
--
-- dead_lettered_at = kedy riadok do dead-letteru prešiel (NULL = nikdy).
-- Jeden UPDATE v store (MarkOutboxDeadLetter) stampuje state, dead_lettered_at,
-- last_attempt_at aj last_error naraz (PIT-2026-0913-007: žiadny stale
-- read-modify-write).
ALTER TABLE notification_outbox ADD COLUMN dead_lettered_at timestamptz;

-- CHECK rozširujeme cez DROP + ADD: pomenovaný constraint sa nedá „upraviť"
-- bez rekonštrukcie a neznáma hodnota musí padnúť na vpise (rovnaká disciplína
-- ako 000023).
ALTER TABLE notification_outbox DROP CONSTRAINT notification_outbox_state_check;
ALTER TABLE notification_outbox ADD CONSTRAINT notification_outbox_state_check
    CHECK (state IN ('pending', 'delivered', 'failed', 'dead_letter'));

-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
