// Reziduálne 0 % / nízke funkcie balíka store (krok S4, CT-2).
//
// Tri triedy testov, všetky overené z kódu (žiadne hádanie kontraktu):
//
//  1. ČISTÉ unit testy (bez DB) — store.DefaultConfig/ConfigFromEnv (config parse
//     + env roundtrip + fail-loud na GNOT_DB_MAX_CONNS), store.RedactDSN (tajomstvo
//     sa NIKDY neemituje, gitleaks-clean fake DSN), migrate pooler-reject cesta
//     (ensureDirectDSN: DDL cez PgBouncer je zakázané, §4.2).
//  2. investigate_bridge.Get (hit case) + clampInt32 (G115 saturácia na int32
//     bounds — cez reálnu Create→Get cestu, lebo clampInt32 je neexportovaný).
//  3. DB testy — repo_notification.LastSentForRuleCluster (prázdny prípad = zero+nil
//     cez MAX() agregát, hit prípad), repo_stats empty-range (žiadne riadky = prázdny
//     výsledok, nie chyba; guard !to.After(from)), repo_evidence materialize
//     (UTF-8-safe orez excerptu + legacy 262144-byte hranica: valid at limit).
//
// Poznámka: migrate."MigrateUp na prázdnej druhej DB + idempotentnosť" už plne
// kryje migrate_test.go (TestMigrateUpIsIdempotent / TestMigrateDownToZeroThenReUp) —
// podvojná implementácia by bola scope creep, preto sa tu neopakuuje.
package store_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ------------------------------------------------------------------ čisté unit --

// TestDefaultConfig — hodnoty pre in-cluster chod (§4.2 malé pooly pred
// PgBouncer). Overujeme doslovné defaulty, nie len „nie je prázdne".
func TestDefaultConfig(t *testing.T) {
	cfg := store.DefaultConfig()
	eq(t, "database_url", cfg.DatabaseURL, store.DefaultDatabaseURL)
	eq(t, "max_conns", cfg.MaxConns, int32(4))
	eq(t, "min_conns", cfg.MinConns, int32(1))
	eq(t, "max_conn_lifetime", cfg.MaxConnLifetime, 30*time.Minute)
	eq(t, "max_conn_idle_time", cfg.MaxConnIdleTime, 5*time.Minute)
	eq(t, "health_check_period", cfg.HealthCheckPeriod, time.Minute)
	eq(t, "connect_timeout", cfg.ConnectTimeout, 10*time.Second)
	eq(t, "application_name", cfg.ApplicationName, "gnothective")
}

// TestConfigFromEnv — default prekrytý env; GNOT_DB_MAX_CONNS = chyba (žiadne
// tiché ignorovanie preklepu). Chybná hodnota sa hlási fail-loud s menom premennej.
func TestConfigFromEnv(t *testing.T) {
	// prázdne env → ekvivalent DefaultConfig.
	t.Setenv(store.EnvDatabaseURL, "")
	t.Setenv(store.EnvPoolMaxConns, "")
	base := store.DefaultConfig()
	cfg, err := store.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv bez env: %v", err)
	}
	eq(t, "database_url", cfg.DatabaseURL, base.DatabaseURL)
	eq(t, "max_conns", cfg.MaxConns, base.MaxConns)
	eq(t, "min_conns", cfg.MinConns, base.MinConns)

	// GNOT_DATABASE_URL prepíše default.
	t.Setenv(store.EnvDatabaseURL, "postgres://override/db")
	cfg, err = store.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv override DSN: %v", err)
	}
	eq(t, "database_url_override", cfg.DatabaseURL, "postgres://override/db")

	// GNOT_DB_MAX_CONNS platné → MaxConns + MinConns=1.
	t.Setenv(store.EnvPoolMaxConns, "8")
	cfg, err = store.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv max_conns=8: %v", err)
	}
	eq(t, "max_conns", cfg.MaxConns, int32(8))
	eq(t, "min_conns", cfg.MinConns, int32(1))

	// GNOT_DB_MAX_CONNS nečíselné → fail-loud chyba s menom premennej.
	t.Setenv(store.EnvPoolMaxConns, "abc")
	if _, err := store.ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), store.EnvPoolMaxConns) {
		t.Fatalf("neplatné GNOT_DB_MAX_CONNS: očakávaná chyba s %s, got %v", store.EnvPoolMaxConns, err)
	}

	// GNOT_DB_MAX_CONNS <= 0 → fail-loud chyba.
	t.Setenv(store.EnvPoolMaxConns, "0")
	if _, err := store.ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "> 0") {
		t.Fatalf("GNOT_DB_MAX_CONNS=0: očakávaná chyba, got %v", err)
	}
}

// TestRedactDSN — do logu/ladenia ide DSN BEZ hesla. Overujeme na fake DSN
// (postgres://user:SECRET@host/db — žiadna reálna kredenciála, gitleaks-clean):
// tajomstvo sa nesmie objaviť vo výstupe, ale host/port/dbname/user + maska áno.
func TestRedactDSN(t *testing.T) {
	const secret = "s3cr3t-pw-value"
	dsn := "postgres://user:" + secret + "@db.example.com:5432/mydb?sslmode=disable"

	// Hermetizácia pgx env-merge: pgconn.ParseConfig merguje PG* env premenné do configu.
	// Bez tohto test false-FAILuje na strojoch s nastaveným PGPASSWORD/PGUSER.
	t.Setenv("PGPASSWORD", "")
	t.Setenv("PGUSER", "")
	t.Setenv("PGPASSFILE", "")

	got := store.RedactDSN(dsn)
	// tajomstvo sa NIKDY neemituje.
	if strings.Contains(got, secret) {
		t.Fatalf("RedactDSN vylil tajomstvo do výstupu: %q", got)
	}
	for _, want := range []string{"host=db.example.com", "port=5432", "dbname=mydb", "user=user", "password=***"} {
		if !strings.Contains(got, want) {
			t.Fatalf("RedactDSN=%q neobsahuje očakávanú zložku %q", got, want)
		}
	}

	// DSN bez hesla → žiadna password časť.
	if noPW := store.RedactDSN("postgres://db.example.com/mydb"); strings.Contains(noPW, "password") {
		t.Fatalf("DSN bez hesla nemá obsahovať password: %q", noPW)
	}

	// neplatný DSN → marker (nie panic, nie prázdny reťazec).
	if bad := store.RedactDSN("not a dsn at all"); bad != "<neplatný DSN>" {
		t.Fatalf("neplatný DSN: očakávané <neplatný DSN>, got %q", bad)
	}
}

// TestMigratorRejectsPoolerDSN — ensureDirectDSN: DDL nikdy cez PgBouncer (session-
// level DDL zámky by držala iná session, §4.2 + §10.3). NewMigrator
// volá ensureDirectDSN ešTE pred sql.Open/ping, takže pooler host padne rýchlo a bez
// DB pripojenia, presne na tejto kontrole (heuristika podľa „pooler" v hoste).
func TestMigratorRejectsPoolerDSN(t *testing.T) {
	_, err := store.NewMigrator("postgres://user:pass@pooler-rw.example.com:5432/db")
	if err == nil {
		t.Fatal("migrácia cez pooler má byť zamietnutá (ensureDirectDSN)")
	}
	if !strings.Contains(err.Error(), "pooler") {
		t.Fatalf("chyba nespomína 'pooler' (ensureDirectDSN pooler-reject): %v", err)
	}
	// chyba má poradiť vedomú obchádzku (GNOT_MIGRATE_ALLOW_POOLER).
	if !strings.Contains(err.Error(), store.EnvAllowPoolerMigrations) {
		t.Fatalf("chyba nemá poradiť %s ako vedomú obchádzku: %v", store.EnvAllowPoolerMigrations, err)
	}
}

// -------------------------------------------------------- investigate_bridge --

// TestInvestigateBridgeGet — hit case: bridge.Get načíta investigáciu podľa ID a
// zmapuje store riadok na core investigate.Investigation (ID/ClusterID ako kanonický
// reťazec, State/Attempt konverzie). not-found prípad už kryje TestNotFoundGetters.
func TestInvestigateBridgeGet(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		cluster := newCluster(ctx, t, repos)
		inv := newInvestigation(ctx, t, repos, cluster.ID)

		bridge := store.NewInvestigationBridge(db)
		got, err := bridge.Get(ctx, inv.ID.String())
		if err != nil {
			return fmt.Errorf("bridge.Get: %w", err)
		}
		eq(t, "id", got.ID, inv.ID.String())
		eq(t, "cluster_id", got.ClusterID, cluster.ID.String())
		eq(t, "state", string(got.State), inv.State)
		eq(t, "attempt", got.Attempt, int(inv.Attempt))
		if !got.FinishedAt.IsZero() {
			t.Fatalf("FinishedAt má byť zero (netrminálna investigácia), got %v", got.FinishedAt)
		}
		return nil
	})
}

// TestInvestigateBridgeClampInt32 — clampInt32 je neexportovaný G115 guard (saturácia
// na int32 rozsah), dostupný len cez coreToStore (bridge.Create). Overujeme hranice
// doslovom cez reálnu Create→Get cestu: attempt nad MaxInt32 / pod MinInt32 / na
// hranici / v rozsahu. Bez guardu by hodnota > MaxInt32 padla na int4 stĺpci (PG
// integer = int4) — guard ju saturovaním udrží uložiteľnú.
func TestInvestigateBridgeClampInt32(t *testing.T) {
	cases := []struct {
		name    string
		attempt int
		want    int32
	}{
		{"within", 5, 5},
		{"at_max", int(math.MaxInt32), math.MaxInt32},
		{"above_max", int(math.MaxInt32) + 1, math.MaxInt32},
		{"below_min", int(math.MinInt32) - 1, math.MinInt32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTx(t, func(ctx context.Context, db store.DB) error {
				repos := store.NewRepos(db)
				cluster := newCluster(ctx, t, repos)
				bridge := store.NewInvestigationBridge(db)
				inv := &investigate.Investigation{
					ID: store.NewID().String(), ClusterID: cluster.ID.String(),
					State: "new", Attempt: tc.attempt,
				}
				if err := bridge.Create(ctx, inv); err != nil {
					return fmt.Errorf("bridge.Create attempt=%d: %w", tc.attempt, err)
				}
				got, err := bridge.Get(ctx, inv.ID)
				if err != nil {
					return fmt.Errorf("bridge.Get: %w", err)
				}
				if got.Attempt != int(tc.want) {
					return fmt.Errorf("attempt=%d: clamp=%d, want %d", tc.attempt, got.Attempt, tc.want)
				}
				return nil
			})
		})
	}
}

// ------------------------------------------------- LastSentForRuleCluster (E-13) --

// TestLastSentForRuleCluster — posledná aktivita pravidlo+kopa pre mute_window/
// min_interval enforcement (requirement, AK-501-3). E-13 nemá cluster_id (schéma zamrznutá)
// aktivita sa odvodí cez report → investigation → problem_cluster. Kontrakt z kódu:
// MAX() agregát nad nepráznym výsledkom vždy vráti riadok, takže
//   - prázdny prípad (žiadne notification_sent pre danú dvojicu) = zero hodnoty + nil
//     error (nie ErrNotFound — už kryté v TestZeroValueFetchers),
//   - hit prípad = max sent_at (lastSent) a max retry sent_at (lastRetry).
func TestLastSentForRuleCluster(t *testing.T) {
	// prázdny prípad: žiadne notification_sent → zero + nil.
	t.Run("empty", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			lastSent, lastRetry, err := store.NewPgxNotificationRepository(db).
				LastSentForRuleCluster(ctx, store.NewID(), store.NewID())
			if err != nil {
				return fmt.Errorf("prázdny prípad: %w", err)
			}
			if lastSent.Valid || lastRetry.Valid {
				t.Fatalf("prázdny prípad: očakávané zero hodnoty, got sent=%v retry=%v", lastSent, lastRetry)
			}
			return nil
		})
	})

	// hit prípad: sent + retry riadok viazaný na report→investigation→cluster.
	t.Run("hit", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			cluster := newCluster(ctx, t, repos)
			inv := newInvestigation(ctx, t, repos, cluster.ID)
			rep := newReport(ctx, t, repos, inv.ID, `{}`)

			rule := store.NotificationRule{
				ID: store.NewID(), Match: []byte(`{}`), Channel: "email", Target: "oncall",
				MuteWindow: 3600, MinInterval: 900,
			}
			if err := repos.Notifications.CreateRule(ctx, rule); err != nil {
				return fmt.Errorf("create rule: %w", err)
			}
			sentAt := testTime(-time.Hour)
			retryAt := testTime(-2 * time.Hour)
			if err := repos.Notifications.CreateSent(ctx, store.NotificationSent{
				ID: store.NewID(), RuleID: rule.ID, ReportID: rep.ID, SentAt: tstz(sentAt), Status: "sent",
			}); err != nil {
				return fmt.Errorf("create sent: %w", err)
			}
			if err := repos.Notifications.CreateSent(ctx, store.NotificationSent{
				ID: store.NewID(), RuleID: rule.ID, ReportID: rep.ID, SentAt: tstz(retryAt), Status: "retry",
			}); err != nil {
				return fmt.Errorf("create retry: %w", err)
			}

			lastSent, lastRetry, err := repos.Notifications.LastSentForRuleCluster(ctx, rule.ID, cluster.ID)
			if err != nil {
				return fmt.Errorf("hit prípad: %w", err)
			}
			// lastSent = MAX(sent_at WHERE sent_at NOT NULL) cez všetky riadky = sentAt.
			if !lastSent.Valid || !lastSent.Time.Equal(sentAt) {
				t.Fatalf("lastSent = %v, want %v", lastSent, tstz(sentAt))
			}
			// lastRetry = MAX(CASE WHEN status='retry' THEN COALESCE(sent_at, now())) = retryAt.
			if !lastRetry.Valid || !lastRetry.Time.Equal(retryAt) {
				t.Fatalf("lastRetry = %v, want %v", lastRetry, tstz(retryAt))
			}
			return nil
		})
	})
}

// ------------------------------------------------------------------ repo_stats --

// TestStatsEmptyRange — agregáty nad prázdnym oknom: žiadne riadky v rozsahu =
// prázdny výsledok (nil slice), NIE chyba. Guard !to.After(from) (polootvorené
// [from, to)) navyše vracia nil bez dotazu — overujeme oba behaviour.
func TestStatsEmptyRange(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		stats := store.NewPgxStatsReader(db)
		from := testTime(-24 * time.Hour)
		to := testTime(0)

		// platné okno, žiadne dáta → prázdne výsledky.
		vd, err := stats.VerdictStatsByDay(ctx, from, to)
		if err != nil {
			return fmt.Errorf("VerdictStatsByDay prázdne okno: %w", err)
		}
		if len(vd) != 0 {
			return fmt.Errorf("VerdictStatsByDay: %d riadkov, want 0 (prázdny rozsah)", len(vd))
		}
		tc, err := stats.TokenCostByDay(ctx, from, to)
		if err != nil {
			return fmt.Errorf("TokenCostByDay prázdne okno: %w", err)
		}
		if len(tc) != 0 {
			return fmt.Errorf("TokenCostByDay: %d riadkov, want 0 (prázdny rozsah)", len(tc))
		}

		// guard: to nie je po from (rovnaký instant) → nil + nil bez dotazu.
		guardFrom := testTime(0)
		guardTo := testTime(0)
		vd0, err0 := stats.VerdictStatsByDay(ctx, guardFrom, guardTo)
		if err0 != nil {
			return fmt.Errorf("VerdictStatsByDay guard (!to.After(from)): %w", err0)
		}
		if len(vd0) != 0 {
			return fmt.Errorf("guard má vrátiť nil, got %d riadkov", len(vd0))
		}
		return nil
	})
}

// ------------------------------------------------ evidence materialize boundary --

// TestEvidenceMaterializeUTF8AndSizeBoundary — materializácia excerptu nad raw_result:
//   - UTF-8-safe orez: viacbajtový znak (中, 3 bajty) je umiestnený tesne za bodom
//     rezu (evidenceExcerptCapBytes-256). safeUTF8PrefixExcerpt musí cúvnuť na
//     hranicu znaku → orezaná excerpta NIKDY neláme viacbajtový kód (žiadny U+FFFD).
//   - 262144-byte hranica: raw_result presne na starom strope 000006 (pred
//     migráciou 000043 = 256 KB) prejde (valid at limit); tesne nad ním už tiež
//     prejde (nový strop 16 MiB, review finding), padne až > 16777216
//     (TestStoreCHECKEvidenceSizeLimit).
func TestEvidenceMaterializeUTF8AndSizeBoundary(t *testing.T) {
	// (a) UTF-8-safe truncácia excerptu (> 32 KB cap, ≤ 256 KB CHECK).
	t.Run("utf8_truncation", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			cluster := newCluster(ctx, t, repos)
			inv := newInvestigation(ctx, t, repos, cluster.ID)
			rep := newReport(ctx, t, repos, inv.ID, `{}`)

			// 中 tesne za bodom rezu (cap-256); 9 = dĺžka prefixu `{"blob":"`.
			cutPoint := 32*1024 - 256
			padBefore := cutPoint - len(`{"blob":"`) - 1
			content := strings.Repeat("x", padBefore) + "中" + strings.Repeat("x", 40*1024)
			raw := []byte(`{"blob":"` + content + `"}`)
			if len(raw) <= 32*1024 || len(raw) > 262144 {
				return fmt.Errorf("testovacie dáta mimo okno (32 KB, 256 KB]: len=%d", len(raw))
			}

			if err := repos.Evidence.Create(ctx, store.Evidence{
				ID: store.NewID(), InvestigationID: inv.ID, Tool: "loki_query",
				Query: `{app="utf8"}`, Ts: testTime(0),
				RawResult: raw, ResultHash: "sha256:utf8",
			}); err != nil {
				return fmt.Errorf("create veľká UTF-8 evidence: %w", err)
			}

			found, err := repos.Evidence.MaterializeExcerpts(ctx, inv.ID)
			if err != nil {
				return fmt.Errorf("materialize: %w", err)
			}
			if !found {
				return fmt.Errorf("reportFound = false, pritom report existuje")
			}
			got, err := repos.Reports.Get(ctx, rep.ID)
			if err != nil {
				return fmt.Errorf("get report: %w", err)
			}
			doc := decodeReportDoc(t, got)
			exs := excerptsOf(t, doc)
			if len(exs) != 1 {
				return fmt.Errorf("excerpty = %d, want 1", len(exs))
			}
			e := exs[0]
			if trunc, _ := e["excerpt_truncated"].(bool); !trunc {
				return fmt.Errorf("excerpt_truncated = false pri raw > 32 KB cap")
			}
			exObj, ok := e["excerpt"].(map[string]any)
			if !ok {
				return fmt.Errorf("truncovaný excerpt nie je objekt: %T", e["excerpt"])
			}
			head, ok := exObj["_truncated_head"].(string)
			if !ok {
				return fmt.Errorf("_truncated_head chýba / nie je reťazec")
			}
			// U+FFFD = znak rozbitý rezom v strede viacbajtového kódu; jeho výskyt by
			// znamenal, že safeUTF8PrefixExcerpt nelámal rez na hranicu znaku.
			if strings.Contains(head, "�") {
				return fmt.Errorf("orezaná excerpta láme viacbajtový znak (UTF-8 rez zlyhal): ...%q", head[len(head)-8:])
			}
			if e["result_hash"] != "sha256:utf8" {
				return fmt.Errorf("result_hash = %v, want sha256:utf8", e["result_hash"])
			}
			return nil
		})
	})

	// (b) legacy 262144-byte hranica: octet_length(raw_result::text) == 262144
	//     (presne starý strop 000006:16) → vpis PREJDE (valid at limit, <= je
	//     inkluzívne; po 000043 je to mid-range, nie strop).
	//     jsonb kanonický text `{"blob": "<content>"}` je o medzeru za dvojbodkou
	//     dlhší než compact vstup, preto content dĺžky 262132 → text presne 262144.
	t.Run("legacy_262144_limit_still_ok", func(t *testing.T) {
		withTx(t, func(ctx context.Context, db store.DB) error {
			repos := store.NewRepos(db)
			cluster := newCluster(ctx, t, repos)
			inv := newInvestigation(ctx, t, repos, cluster.ID)

			const contentLen = 262132 // jsonb text = contentLen + 12 = 262144 (na strome)
			raw := []byte(`{"blob":"` + strings.Repeat("x", contentLen) + `"}`)
			evID := store.NewID()
			if err := repos.Evidence.Create(ctx, store.Evidence{
				ID: evID, InvestigationID: inv.ID, Tool: "t", Query: "q",
				Ts: testTime(0), RawResult: raw, ResultHash: "h",
			}); err != nil {
				return fmt.Errorf("vpis raw_result s octet_length(::text)=262144 má prejsť (valid at limit): %w", err)
			}
			var octet int64
			if err := db.QueryRow(ctx,
				"SELECT octet_length(raw_result::text) FROM evidence WHERE id = $1", evID).
				Scan(&octet); err != nil {
				return fmt.Errorf("octet_length overenie: %w", err)
			}
			if octet != 262144 {
				return fmt.Errorf("octet_length(raw_result::text) = %d, want presne 262144 (na strome CHECK)", octet)
			}
			return nil
		})
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
