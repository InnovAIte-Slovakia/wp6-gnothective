-- notification_outbox — rollback threading stĺpcov .
-- Zrušenie rozšírenia 000027: odstránenie pridaných stĺpcov cluster_id +
-- members. Additívny zásah bol ne-destruktívny (DEFAULTy), DROP COLUMN je
-- jednoznačný opačný krok; dáta v týchto stĺpcoch nemajú iné závislosti
-- (PIT-2026-0917-007: staršie seed dotazy tieto stĺpce nepoužívajú).
ALTER TABLE notification_outbox
    DROP COLUMN members,
    DROP COLUMN cluster_id;
-- Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
