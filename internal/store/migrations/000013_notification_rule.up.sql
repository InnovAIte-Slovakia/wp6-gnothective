-- E-12 notification_rule — pravidlá notifikácií (design catalogue §2 E-12, architecture §2.6).
-- Odvodené: "match" je rezervované kľúčové slovo PG → v DDL aj vo všetkých
-- dotazoch double-quoted ("match"); mute_window/min_interval = integer SEKÚND
-- (PG interval typ by viazal Go stranu na pgtype.Interval; jednotka je
-- deklarovaná COMMENT ON (nie v názve stĺpca), aby name sedelo s design catalogue §2).
CREATE TABLE notification_rule (
    id           uuid    PRIMARY KEY,
    "match"      jsonb   NOT NULL DEFAULT '{}'::jsonb,
    channel      text    NOT NULL,
    target       text    NOT NULL,
    template     text    NOT NULL DEFAULT '',
    mute_window  integer NOT NULL DEFAULT 0,
    min_interval integer NOT NULL DEFAULT 0,
    CONSTRAINT notification_rule_mute_window_nonnegative CHECK (mute_window >= 0),
    CONSTRAINT notification_rule_min_interval_nonnegative CHECK (min_interval >= 0)
);

COMMENT ON COLUMN notification_rule."match" IS 'match dimensions per architecture §2.6 (jsonb)';
COMMENT ON COLUMN notification_rule.mute_window IS 'mute window length in SECONDS (design catalogue §2 E-12)';
COMMENT ON COLUMN notification_rule.min_interval IS 'minimálny odstup medzi notifikáciami v SEKUNDÁCH';
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
