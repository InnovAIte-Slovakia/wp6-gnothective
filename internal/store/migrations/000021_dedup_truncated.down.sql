-- reverz (vid 000021_dedup_truncated.up.sql).
-- Poradie: odpokud nove objekty, navrat stary dedup index.
--
-- ZRETELNE RIZIKO (zdokumentovane v up migracii): stary unique index
-- (ts, md5(raw::text)) je HRUBSI dedup ako dedup_hash, preto ho po retrograde
-- nepustia riadky, co vznikli za cas noveho rezimu a lisia sa raw_line-om,
-- ale md5(raw::text) maju totozne (napr. dva salvage riadky zaliate do
-- rovnakeho jsonb obalu). Taketo riadky je potreba pred down migraciou
-- vycistit RUCNE - migracia sama nic nemaze (destruktivny zasah do dat sa
-- reverzii schemy nezveruje; R1 destructive-action gate).
-- Ak duplikaty nie su, down je uplne reverzibilny (test 000021 up/down/up).

DROP INDEX IF EXISTS orbit_event_ts_idx;

ALTER TABLE orbit_event DROP COLUMN IF EXISTS truncated;
ALTER TABLE orbit_event DROP COLUMN IF EXISTS dedup_hash;

-- Navrat stareho dedup indexu z 000001:48 (veduci stlpec ts + md5(raw::text)).
CREATE UNIQUE INDEX IF NOT EXISTS orbit_event_dedup_key
    ON orbit_event (ts, md5(raw::text));

-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
