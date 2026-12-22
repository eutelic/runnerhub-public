// Package migrations embeds the incremental migrations used by the SQLite store.
package migrations

import _ "embed"

//go:embed 002_pool_trust.up.sql
var PoolTrustUp string

//go:embed 002_pool_trust.down.sql
var PoolTrustDown string

// ControlPlaneBuildUp creates the build marker. Pre-upgrade snapshots need it
// before the store has run its own migrations.
//
//go:embed 003_control_plane_build.up.sql
var ControlPlaneBuildUp string
