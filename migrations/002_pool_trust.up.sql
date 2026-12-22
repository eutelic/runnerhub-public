-- Pools are JSON documents. Backfill only legacy rows, never replace a class.
UPDATE pools
SET data = CAST(json_set(data, '$.trustClass', 'trusted') AS BLOB)
WHERE json_type(data, '$.trustClass') IS NULL;
