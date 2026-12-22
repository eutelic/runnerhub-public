# Database Migrations

The in-code SQLite schema and migration helpers in `internal/store` (applied by `store.OpenSQLite`) are authoritative for the base schema.

Versioned SQL migration files in this directory apply only when explicitly wired into `store.OpenSQLite`.
