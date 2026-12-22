-- Fail the whole statement via pools.data NOT NULL if a downgrade would
-- silently reclassify an untrusted or unknown pool as trusted.
UPDATE pools
SET data = CASE WHEN json_extract(data, '$.trustClass') = 'trusted'
                THEN CAST(json_remove(data, '$.trustClass') AS BLOB)
           END
WHERE json_type(data, '$.trustClass') IS NOT NULL;
