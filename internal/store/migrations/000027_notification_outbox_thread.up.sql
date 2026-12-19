-- notification_outbox — threading stĺpce (architecture:361 E1,
-- design catalogue F-504, design catalogue). ROZŠÍRENIE existujúcej tabuľky 000023, nie nová
-- tabuľa ani E-13: notification_outbox je research-born fronta doručenia mimo
-- E-xx číslovania design catalogue §2 (precedens 000020/000022/000023) a E-13 schéma
-- (notification_sent) ostáva NEZMENENÁ (žiadne ALTERy).
--
-- PREČO rozšírenie 000023 a NIE derivácia cluster_id z obsahu (frozen-spec U1):
-- research (U5) dokázal, že žiadny existujúci stĺpec riadku nenesie cluster_id
-- spoľahlivo (subject ho obsahuje len keď chýbajú služby+kategórie, tier.go:
-- 750-761; body len cez UI link keď GNOT_UI_BASE_URL, tier.go:785-791). Thread
-- hlavičky musia byť deterministické a rovnaké pri retry (frozen-spec 6), preto
-- cluster_id + member fingerprinty potrebujú vlastný stĺpec, nie content-hash.
--
-- Odvodené (konvencie 000023 — rovnaká tabuľka, žiadne nullable texty):
--   - `cluster_id` text NOT NULL DEFAULT '' — kanonické E-03 problem_cluster.ID
--     (notifikačná jednotka E1). Prázdny reťazec = správa nemá klastrový kontext
--     (digest/standalone) ⇒ žiadne threading hlavičky (emit iff cluster_id != '').
--   - `members` text[] NOT NULL DEFAULT '{}' — fingerprinty členov kopy
--     (16-hex sha256, triage/fingerprint.go:166, store/models.go:40); v hlavičke
--     X-Gnothective-Members ako "fp-..." (architecture:361 „members: fp-abc123").
--     Prázdne pole = správa bez členov; fingerprinty sú hashe ⇒ žiadne raw dáta
--     v hlavičke (frozen-spec must-not-do).
ALTER TABLE notification_outbox
    ADD COLUMN cluster_id text NOT NULL DEFAULT '',
    ADD COLUMN members    text[] NOT NULL DEFAULT '{}';
-- Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
