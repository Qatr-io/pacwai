-- 0015_provider_models: manually administered model catalogs.
-- Every provider starts with an empty catalog. Existing rows therefore receive
-- [] from the column default; the constraint prevents non-array JSON values.
ALTER TABLE model_provider
  ADD COLUMN models jsonb NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE model_provider
  ADD CONSTRAINT ck_model_provider_models_array
    CHECK (jsonb_typeof(models) = 'array');