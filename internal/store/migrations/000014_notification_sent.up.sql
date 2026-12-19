-- E-13 notification_sent — outbox notifikácií (design catalogue §2 E-13).
-- Odvodené: status = pending|retry|sent|failed doslovne z design catalogue §2 (outbox
-- stav); report_id NULL-able (notifikácia môže predchádzať reportu / digest
-- vlákno); FK RESTRICT — história notifikácií (vlákno klastra, ERD) sa nemaže.
CREATE TABLE notification_sent (
    id        uuid        PRIMARY KEY,
    rule_id   uuid        NOT NULL,
    report_id uuid,
    sent_at   timestamptz,
    status    text        NOT NULL DEFAULT 'pending',
    CONSTRAINT notification_sent_status_check
        CHECK (status IN ('pending', 'retry', 'sent', 'failed')),
    CONSTRAINT notification_sent_rule_fkey
        FOREIGN KEY (rule_id) REFERENCES notification_rule (id) ON DELETE RESTRICT,
    CONSTRAINT notification_sent_report_fkey
        FOREIGN KEY (report_id) REFERENCES report (id) ON DELETE RESTRICT
);

CREATE INDEX notification_sent_rule_idx ON notification_sent (rule_id);
CREATE INDEX notification_sent_report_idx ON notification_sent (report_id);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
