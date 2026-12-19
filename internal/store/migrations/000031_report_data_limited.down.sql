-- report.data_limited + data_limited_sources — revert (I3,
-- migrácia 000031). Additívny zásah bol ne-destruktívny (DEFAULTy), DROP
-- stĺpcov je jednoznačný opačný krok; nové stĺpce nemajú iné závislosti
-- (staršie dotazy ich nepoužívajú — aditívum).
ALTER TABLE report
    DROP COLUMN IF EXISTS data_limited,
    DROP COLUMN IF EXISTS data_limited_sources;
-- Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
