-- arbitration — perzistentná stopa behu slepej arbitráže (
-- S-M2 item 4; design catalogue §3.2(f)). NOVÁ tabuľa, nie E-entita
-- design catalogue §2 — rovnaký precedens ako 000020 orbit_env_snapshot, 000024 mute_rule
-- a 000036 review_queue (research-born tabuľa mimo E-xx číslovania).
--
-- PREČO: S-M2 žiada „výstup štruktúrovane do DB (arbitration záznam,
-- nie do reportu)" v tvare {m1a, m1b, m8, false_proven_ids[],
-- missed_proven_ids[]}. Doteraz žil aggregate len v `arbitration.json` fixture
-- (S-M2 fixture-first interpretácia, note 7274): fixture sa necommituje pri
-- každom behu a nenese stopu, KEDY a S AKÝM modelom meranie vzniklo. Tabuľka
-- drží BEH (nie entries — tie ostávajú v korpuse), aby ďalší cyklus vedel
-- porovnať beh proti behu bez parsovania markdownu.
--
-- Odvodené konvencie (000036 review_queue / 000024 mute_rule):
--   - `created_at` timestamptz NOT NULL DEFAULT now — pečiatka behu;
--   - `actor` a `note` NOT NULL — kto a prečo (EU AI Act Art. 14 stopa);
--   - `counts` a `spot_check` jsonb — store obsah neinterpretuje (konvencia
--     models.go): counts = verný ArbitrationCounts snapshot, spot_check =
--     ["<investigation_id>", ...] deterministickej vzorky (+ neskôr ľudské
--     verdikty, ktoré dopĺňa RecordSpotCheckVerdicts);
--   - `false_proven_ids` a `missed_proven_ids` sú text[] — hodnota JE zoznam
--     ID, takže patrí do poľa (dotazovateľné, bez dvojitého kódovania);
--   - `blindness_note` NOT NULL DEFAULT '' — korpus neeviduje producentský
--     model, sleposť sa nedá vynútiť, iba zdokumentovať (arbitrate.go:140).
CREATE TABLE arbitration (
    id                BIGSERIAL        PRIMARY KEY,
    created_at        TIMESTAMPTZ      NOT NULL DEFAULT now(),
    corpus_digest     TEXT             NOT NULL,
    scope             TEXT             NOT NULL,
    model             TEXT             NOT NULL,
    schema_version    INT              NOT NULL,
    m1a               DOUBLE PRECISION NOT NULL,
    m1b               DOUBLE PRECISION NOT NULL,
    m8                DOUBLE PRECISION NOT NULL,
    false_proven_ids  TEXT[]           NOT NULL DEFAULT '{}',
    missed_proven_ids TEXT[]           NOT NULL DEFAULT '{}',
    counts            JSONB            NOT NULL DEFAULT '{}',
    parse_errors      INT              NOT NULL DEFAULT 0,
    blindness_note    TEXT             NOT NULL DEFAULT '',
    spot_check        JSONB            NOT NULL DEFAULT '[]',
    actor             TEXT             NOT NULL,
    note              TEXT             NOT NULL DEFAULT '',
    CONSTRAINT uq_arbitration_run UNIQUE (corpus_digest, scope, model)
);

-- Metriky sú podiely (metrics.go): hodnota mimo <0,1> je chyba zápisu, nie
-- meranie. CHECK je posledná záchranná sieť (štýl 000034/000036) — neznámy
-- stav padá na vpise, nie pri čítaní reportu.
ALTER TABLE arbitration
    ADD CONSTRAINT arbitration_metrics_check
        CHECK (m1a >= 0 AND m1a <= 1
           AND m1b >= 0 AND m1b <= 1
           AND m8 >= 0 AND m8 <= 1
           AND parse_errors >= 0);

-- Latest lookup: ďalší cyklus číta najnovší beh (voliteľne pre konkrétny
-- korpus) — index drží dotaz mimo seq scanu aj pri rastúcej histórii behov.
CREATE INDEX arbitration_latest_idx
    ON arbitration (created_at DESC, id DESC);
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
