-- dedup + truncation perzistencia (
-- design catalogue F-102/F-103, design catalogue implementation-plan D1/D2).
-- Komentare su ASCII zamerne: diacritika v migranom SQL bola v minulosti
-- source mutated glyphov (PIT-2026-0048/0054), a DDL subor je posledne
-- miesto, kde sa nesmie menit ani jeden byte navic.
--
-- Kanonicka forma dedup kljuca (D1) - ZDROJ PRAVDY je Go pomocka
-- internal/core/ingest/dedup.go, NIE tento subor:
--
--   canonical  = ts.UTC().Format(time.RFC3339Nano) + "\n" + raw_line
--   dedup_hash = hex(sha256(canonical))              -- 64 hex znakov
--
-- SQL sa tato forma neda presne zopakovat (2 dovody):
--   1. orbit_event.ts je timestamptz z MIKROSEKUNDOVYM rozlisenim, Loki
--      peciatka ma NANOSEKUNDY - Go canonical sa pocita z ns casu, ktory
--      stlpec neuchova (to_char ho vzdy zuzi na 6 desatinnych miest).
--   2. RFC3339Nano kraci trailing nuly desatin a pri nulovych desatinach
--      vynecha ciarku - to_char takyto tvar bez regex normalizacie nevieme.
--
-- Preto stare riadky (z pred migracie) dostavaju dedup_hash s DISTINCT
-- namespace 'legacy:' + hex sha256(to_char(ts UTC, mikro) || newline || raw):
--   (a) nikdy neziju s Go kluca mi forward ingestov (inny tvar -> iny hash),
--   (b) navzajom su unique - stary UNIQUE index (ts, md5(raw::text)) zakazoval
--       zopakovat ten isty (ts, raw) pareja a our legacy hash je funkciou
--       prave tejto dvojice (md5 kolizia by bola len teoreticka, raw::text je
--       vo vstupe hashovana cela),
--   (c) replay OLD riadkov po migracii dostane Go hash, teda sa vlozi druhy
--       riadok - akceptovane: 30-dnova retencia, ingest cerpa len nove okna
--       (watermark) a ziadny konzument sa na identicke hashe starych riadkov
--       nespolieha. Forward ingest pocita kluc VYHRADNE ingest.DedupHash,
--       teda vzdy bez 'legacy:' prefixu. Replay AC test (store) kryje rovnost
--       Go formy; SQL/GO identita pre pred-migracne riadky NIE JE POZADOVANA.
--
-- Stary expresny index (ts, md5(raw::text)) z 000001:48 sa NAMIENA unique
-- indexom na dedup_hash. Jeho druhy vyznam (veduci stlpec ts pre range skeny
-- retention cleanupu, poznamka 000001:46) zachranuje samostatny neunique
-- index orbit_event_ts_idx - bez neho by davkovy cleanup (design catalogue DS-02) aj
-- ListRecent padli na full DB scan. Nie je to suast povodnej specifikacie, je
-- to suast "index swapu": vymenit index za iny neznamena odstranit aj ten,
-- co inym dotazom sluzil.
--
-- truncated (D2): konstantny DEFAULT false je OK - Postgres zakazuje odkaz na
-- druhy stlpec v DEFAULT (PIT-2026-0049), konstantu zvlada metadata-only (bez
-- rewrite tabulky).

-- ---------------------------------------------------------------- dedup_hash
ALTER TABLE orbit_event ADD COLUMN IF NOT EXISTS dedup_hash text;

-- 3-krokovy vzor PIT-2026-0049: pridat nullable -> backfill -> SET NOT NULL.
-- E E'\n' (nie 'ln'): standard_conforming_strings=on, bez E by to bol
-- literalny backslash-n, nie newline - tvar by sa lis od Go kanonickej formy.
UPDATE orbit_event
SET dedup_hash = 'legacy:' || encode(sha256(
        (to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
            || E'\n' || raw::text)::bytea),
        'hex')
WHERE dedup_hash IS NULL;

ALTER TABLE orbit_event ALTER COLUMN dedup_hash SET NOT NULL;

COMMENT ON COLUMN orbit_event.dedup_hash IS
    'dedup kľúč = hex sha256(RFC3339Nano(ts) || newline || raw_line); '
    'počíta ingest.DedupHash (F-102, plan D1); staré riadky z pred migrácie '
    'majú namespace legacy: (SQL neopakuje ns/RFC3339Nano tvar)';

-- ON CONFLICT (dedup_hash) ciel - jedinecnost KANONICKEHO kluca, nie
-- (ts, md5(raw::text)): dva rozne raw_line sa mozu zaliat do rovnakeho jsonb
-- (whitespace, salvage obal) a naopak.
CREATE UNIQUE INDEX IF NOT EXISTS orbit_event_dedup_hash_uniq
    ON orbit_event (dedup_hash);

-- Stary dedup index mizne (nahradeny orbit_event_dedup_hash_uniq).
DROP INDEX IF EXISTS orbit_event_dedup_key;

-- Range skeny po ts (retention cleanup design catalogue DS-02, ListRecent): index,
-- ktory doteraz poskytoval vedeny stlpec ts stareho unique indexu.
CREATE INDEX IF NOT EXISTS orbit_event_ts_idx ON orbit_event (ts);

-- ---------------------------------------------------------------- truncated
ALTER TABLE orbit_event ADD COLUMN IF NOT EXISTS truncated boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN orbit_event.truncated IS
    'true = riadok bol neúplný (256 KB strop Loki), uložený salvage cestou '
    '(predné polia + príznak), nikdy nie tichý drop (F-103)';

-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
