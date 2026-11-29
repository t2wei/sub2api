-- [OXSCI] P198 T8: fallback composite routes. A route marked fallback applies
-- only while the group has no account of the requested model's own platform
-- (native first); unmarked routes keep winning as before. Add-only: existing
-- routes default to false, and binaries built before this column ignore it.
ALTER TABLE composite_model_routes
    ADD COLUMN IF NOT EXISTS fallback BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN composite_model_routes.fallback IS
    'Applies only when the group has no account of the model''s own platform (P198 T8)';
