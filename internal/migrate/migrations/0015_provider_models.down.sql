-- 0015_provider_models: reverse the manually administered model catalog.
-- Check before any DDL: dropping a non-empty catalog would be data loss, so
-- the downgrade fails loudly (the same conservative pattern as 0013).
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM model_provider WHERE jsonb_array_length(models) > 0) THEN
    RAISE EXCEPTION '0015 down: empty or delete provider model catalogs first';
  END IF;
END $$;

ALTER TABLE model_provider DROP CONSTRAINT IF EXISTS ck_model_provider_models_array;
ALTER TABLE model_provider DROP COLUMN models;