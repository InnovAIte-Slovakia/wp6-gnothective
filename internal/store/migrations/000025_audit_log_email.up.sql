-- audit_log email — identita autora mutácie (F-607/GitLab
-- architecture:496 "každá mutácia zapisuje subject+email+rola+endpoint+hash").
-- Pridané ako samostatný stĺpec, nie redesign schémy (D1 frozen-spec v2):
-- prázdna hodnota = anonymný subjekt / žiadny autentikátor, konzistentné
-- s NOT NULL DEFAULT '' konvenciou (000024:26 created_by; idempotency
-- anonymousSubject). Email sa neukladá keď subjekt je "anonymous".
ALTER TABLE audit_log
    ADD COLUMN email text NOT NULL DEFAULT '';
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
