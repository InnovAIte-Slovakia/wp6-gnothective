-- Orbit environment snapshot — stav prostredia per zdroj (design catalogue F-104,
-- architecture §2.1). Nová tabuľa migráciou 000020:
-- environment-summary nie je E-entita design catalogue §2 (vznikla až decided
-- research), preto nemá E-xx číslo.
-- Odvodené: source = PK text (konfiguračná entita menovaná v odpovedi API —
-- tá istá úvaha ako ingest_source.name, nie uuid); state = CHECK nad
-- NOISY|TROUBLED|SILENT (architecture:82 — jediná známá množina, neznáma hodnota
-- musí padnúť na vpise, nie sa ticho hromadiť); trend/last_finding = jsonb
-- bez dekódovania tvaru (store nepozná doménu, architecture §4.5; prvky trendu sú
-- Unknown U1 → úschova verbatim, nič nezmizne); max_severity_recent NULL-able
-- + last_finding NULL-able (zdroj bez nedávnych nálezov má reálne NULL —
-- SILENT stav); synced_at = čas posledného úspešného snapshotu.
-- Sémantika: SNAPSHOT OVERWRITE — riadok hovorí pravdu o poslednom ticku
-- (repo cestou ON CONFLICT (source) DO UPDATE), nie históriu; historické
-- trendy sú nad rámec v1 (trend pole je trend z Orbitu, nie naša kronika).
CREATE TABLE orbit_env_snapshot (
    source              text        PRIMARY KEY,
    state               text        NOT NULL,
    trend               jsonb       NOT NULL DEFAULT '[]'::jsonb,
    last_finding        jsonb,
    max_severity_recent text,
    synced_at           timestamptz NOT NULL,
    CONSTRAINT orbit_env_snapshot_state_check
        CHECK (state IN ('NOISY', 'TROUBLED', 'SILENT'))
);
-- AC design catalogue "TROUBLED trendy v DB": filtr prioritizácie číta podľa
-- stavu (ListEnvSnapshots(states...)); tabuľa je malá (jedny riadok na
-- zdroj), index je pre uniformitu s ostatnými filtrami.
CREATE INDEX orbit_env_snapshot_state_idx ON orbit_env_snapshot (state);
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
