// Build identita bežiaceho image (review finding D-1) — /healthz a /version.
//
// PREČO (incident): demo beh 2026-10-21 bežal image ccedec0f, kým fix #209 bol
// zmergovaný 2026-10-22. Regresia (statuses UNRESOLVED v DB vs eliminated/active
// v report.json) ostala bez signálu, lebo /healthz ani /version nevedeli
// povedať, KTORÝ commit beží — produkčne zelené, ale staré. Preto obe odpovede
// nesú build_sha + build_time + schema_version: hodnoty porovnateľné s
// `docker inspect` labelmi image (org.opencontainers.image.revision/created)
// a s `git rev-parse HEAD`.
//
// LDflags: build_sha/build_time sú var v domain balíku (rovnaká cesta ako
// ServiceVersion, .gitlab-ci.yml build stage -X). Bez injekcie = "unknown".
//
// schema_version: najvyššia migrácia, ktorú binárka pozná z embed FS — ten istý
// zdroj, ktorý store.BootMigrateGuard porovnáva s live DB pri boote (#199).
// api nesmie importovať store (§4.5), preto hodnotu dodáva kompozičný
// koreň cez úzky čítací seam; nil seam = "unknown". Liveness cesta sa NIKDY
// nedotýka DB (F-803 semantika /healthz sa nemení).
package api

import "github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"

// BuildInfo — identita bežiaceho buildu pre /healthz + /version (D-1).
type BuildInfo struct {
	// SHA — plný commit SHA z CI (rovná sa docker labelu
	// org.opencontainers.image.revision a `git rev-parse HEAD`); "unknown"
	// pri lokálnom builde bez ldflags.
	SHA string
	// Time — čas commitu z CI (CI_COMMIT_TIMESTAMP, RFC 3339); "unknown"
	// pri lokálnom builde bez ldflags.
	Time string
	// SchemaVersion — najvyššia migrácia v embed FS tejto binárky;
	// "unknown" bez nasadeného seamu.
	SchemaVersion string
}

// SchemaVersionProvider — čítací seam verzie schémy. Implementáciu nasadí
// kompozičný koreň (cmd/gnothective adaptér nad store.LatestMigration).
type SchemaVersionProvider interface {
	// SchemaVersion — verzia schémy, ktorú binárka pozná (čitateľný reťazec;
	// prázdny reťazec = neznáma → odpoveď nesie "unknown").
	SchemaVersion() string
}

// WithSchemaVersion — nasadí seam verzie schémy na /healthz + /version.
// Bez nasadenia obe odpovede nesú "unknown" (rovnaká nil-seam kultúra ako
// WithHealthStatus: chýbajúci zdroj sa nepredstiera).
func WithSchemaVersion(p SchemaVersionProvider) ServerOption {
	return func(s *Server) { s.schemaVersion = p }
}

// buildInfo — aktuálna identita buildu. ldflag polia čítané z domain (jediný
// zdroj pravdy, žiadna duplicita reťazcov), schema_version zo seamu.
func (s *Server) buildInfo() BuildInfo {
	bi := BuildInfo{
		SHA:           domain.ServiceBuildSHA,
		Time:          domain.ServiceBuildTime,
		SchemaVersion: domain.UnknownBuildValue,
	}
	if s.schemaVersion != nil {
		if v := s.schemaVersion.SchemaVersion(); v != "" {
			bi.SchemaVersion = v
		}
	}
	return bi
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
