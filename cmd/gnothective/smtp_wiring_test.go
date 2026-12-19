package main

// requirement S5: montáž SMTP transportu do kompozičného koreňa. Dva mosty
// ktoré inak nikto neoverí: (1) doručací transport workera sa montuje z §4.3
// configu tou istou konštrukciou ako main.go (env → config → NewSmtpTransport),
// (2) non-nil transport prechádza cez nil-guard workera bez WARN (guard ostáva
// len pre nil/fallback stav). Čistá jednotka: žiadne DB, žiadny docker, žiadny
// reálny relay (Check so zrušeným ctx, nie dial).

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// stubSMTPTransport — nečinný notify.DeliverySeam pre test outbox workera:
// Deliver nič neodošle (vráti nil = úspech bez I/O). Stačí na dôkaz, že non-nil
// transport prechádza nil-guardom workera bez WARN (TestOutboxWorkerWithTransportNoWarn).
type stubSMTPTransport struct{}

func (stubSMTPTransport) Deliver(context.Context, notify.OutboxMessage) error { return nil }

// TestSMTPDeliveryTransportFromConfig — doručací transport workera (main.go) sa
// montuje z §4.3 configu: tá istá konštrukcia NewSmtpTransport(SmtpConfig{...}),
// akú robí main.go z appCfg.Smtp*. Overenie cez config.Load s env override
// (house pattern serviceEnv): (a) platné hodnoty ⇒ konštrukcia nesmie zlyhať ani
// vrátiť nil; (b) neplatný starttls ⇒ fail-fast chyba (konštrukcia chybu nesmie
// prehltnúť — inak by montáž v main.go ticho pokračovala s rozbitým odosielačom).
func TestSMTPDeliveryTransportFromConfig(t *testing.T) {
	// config.Load vyžaduje aspoň secret premenné + deploy_env (inak collect-all
	// chyba); SMTP premenné majú defaulty, test ich ale prepíše override na
	// overenie mapovania.
	t.Setenv("GNOT_DEPLOY_ENV", "dev")
	t.Setenv("GNOT_LITELLM_KEY", "test-key-not-secret")
	t.Setenv("ORBIT_DB_DSN", "postgres://user@127.0.0.1:1/none?sslmode=disable")
	t.Setenv("GNOT_SMTP_HOST", "relay.override.example.com")
	t.Setenv("GNOT_SMTP_PORT", "587")
	t.Setenv("GNOT_SMTP_FROM", "override@example.com")
	t.Setenv("GNOT_SMTP_STARTTLS", "auto")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v (montážny koreň musí načítať §4.3 config)", err)
	}
	if cfg.SmtpHost != "relay.override.example.com" || cfg.SmtpPort != 587 ||
		cfg.SmtpFrom != "override@example.com" || cfg.SmtpStartTLS != "auto" {
		t.Fatalf("SMTP env override sa nenačítal: host=%q port=%d from=%q starttls=%q",
			cfg.SmtpHost, cfg.SmtpPort, cfg.SmtpFrom, cfg.SmtpStartTLS)
	}

	tr, trErr := notify.NewSmtpTransport(notify.SmtpConfig{
		Host:     cfg.SmtpHost,
		Port:     cfg.SmtpPort,
		From:     cfg.SmtpFrom,
		StartTLS: cfg.SmtpStartTLS,
	})
	if trErr != nil {
		t.Fatalf("NewSmtpTransport z configu: %v (platné §4.3 hodnoty nesmú zlyhať)", trErr)
	}
	if tr == nil {
		t.Fatal("transport musí byť non-nil po platnej konštrukcii")
	}

	// Dôkaz funkčnosti (nie inertný nil): Check so zrušeným kontextom vráti chybu
	// kontextu, nie panic — transport je skutočný objekt, nie nil.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tr.Check(ctx); err == nil {
		t.Fatal("Check zrušeného ctx musí vrátiť chybu (transport nie je nil/inertný)")
	}
}

// TestSMTPTransportConstructionFailFast — konštrukcia z neplatného configu musí
// vrátiť chybu (fail-fast), nie zložený polovičný transport. main.go túto chybu
// použije na rušenie štartu (nesmie ju prehltnúť).
func TestSMTPTransportConstructionFailFast(t *testing.T) {
	// starttls != "auto" je jediná norma (frozen-spec: overenie sa nikdy nevypína).
	_, err := notify.NewSmtpTransport(notify.SmtpConfig{
		Host:     config.DefaultSmtpHost,
		Port:     config.DefaultSmtpPort,
		From:     config.DefaultSmtpFrom,
		StartTLS: "off",
	})
	if err == nil {
		t.Fatal("starttls != auto musí zlyhať (overenie sa nikdy nevypína)")
	}
}

// TestOutboxWorkerWithTransportNoWarn — M4b: worker so zapojeným (non-nil)
// transportom z main.go NEmusí hlásiť „transport nie je zapojený" WARN — guard
// je synchronický (pred gorutinou) a non-nil transport ním prechádza. Nil-guard
// ostáva len pre testovací/fallback stav (TestOutboxWorkerWarnsOnMissingTransport).
func TestOutboxWorkerWithTransportNoWarn(t *testing.T) {
	logs := &strings.Builder{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	// Poll = hodina: gorutína nabehne, ale začas testu netikne (DrainOnce sa
	// nedotkne fake repo). Guard (repo/transport) je synchronický pred gorutinou.
	w := outboxDrainWiring{
		ctx:       ctx,
		wg:        &wg,
		repos:     store.Repos{Outbox: &fakeOutboxRepo{}},
		depth:     &outboxDepthProvider{},
		appCfg:    config.Config{NotifyOutboxPoll: time.Hour, NotifyOutboxBatchLimit: 5},
		transport: &stubSMTPTransport{}, // non-nil ⇒ prechádza guardom
		now:       lifeNow,
		logger:    invLogger{log: slog.New(slog.NewTextHandler(logs, nil))},
	}
	startOutboxDrainWorker(w)

	if strings.Contains(logs.String(), "transport nie je zapojený") {
		t.Fatalf("worker so zapojeným transportom nesmie hlásiť WARN o nezapojenom transporte: %q", logs.String())
	}

	cancel()
	if !waitGroupWithin(&wg, 2*time.Second) {
		t.Fatal("worker sa musí odpočítať po zrušení ctx")
	}
}

// TestSMTPNewEnvsWiring — D1/D2: dve nové prevádzkové premenné
// musia prejsť celou cestou env → config → SmtpConfig. Allowlist je CSV (položky
// sa trimujú), TLS meno je passthrough. Prázdna/absent hodnota NIE JE chyba:
// prázdny allowlist = fail-closed (nedoručovať nič, nikdy nie allow-all) a
// prázdne TLS meno = overenie voči Hostu (pôvodné správanie). Prázdna POLOŽKA
// v CSV zostáva chyba — tichá medzera v allowliste by z bezpečnostného zoznamu
// spravila klam.
func TestSMTPNewEnvsWiring(t *testing.T) {
	baseEnv := func(t *testing.T) {
		t.Setenv("GNOT_DEPLOY_ENV", "dev")
		t.Setenv("GNOT_LITELLM_KEY", "test-key-not-secret")
		t.Setenv("ORBIT_DB_DSN", "postgres://user@127.0.0.1:1/none?sslmode=disable")
	}

	t.Run("CSV allowlist + TLS meno sa načítajú", func(t *testing.T) {
		baseEnv(t)
		t.Setenv(config.EnvSmtpAllowedDomains, "example.com, example.org")
		t.Setenv(config.EnvSmtpTLSServerName, "mx.example.com")

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		got := cfg.SmtpAllowedDomains
		if len(got) != 2 || got[0] != "example.com" || got[1] != "example.org" {
			t.Fatalf("SmtpAllowedDomains = %#v, očakávam [example.com example.org] (CSV + trim)", got)
		}
		if cfg.SmtpTLSServerName != "mx.example.com" {
			t.Fatalf("SmtpTLSServerName = %q, očakávam mx.example.com (passthrough)", cfg.SmtpTLSServerName)
		}

		// Tá istá montáž ako main.go/deps.go: obe polia musia prejsť do configu
		// transportu (inak by allowlist aj TLS meno ostali mŕtve premenné).
		tr, trErr := notify.NewSmtpTransport(notify.SmtpConfig{
			Host:           cfg.SmtpHost,
			Port:           cfg.SmtpPort,
			From:           cfg.SmtpFrom,
			StartTLS:       cfg.SmtpStartTLS,
			AllowedDomains: cfg.SmtpAllowedDomains,
			TLSServerName:  cfg.SmtpTLSServerName,
		})
		if trErr != nil || tr == nil {
			t.Fatalf("NewSmtpTransport z nových envov: tr=%v err=%v", tr, trErr)
		}
	})

	t.Run("absent = fail-closed allowlist + prázdne TLS meno", func(t *testing.T) {
		baseEnv(t)
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		if cfg.SmtpAllowedDomains != nil {
			t.Fatalf("SmtpAllowedDomains = %#v, očakávam nil (fail-closed, nie allow-all)", cfg.SmtpAllowedDomains)
		}
		if cfg.SmtpTLSServerName != "" {
			t.Fatalf("SmtpTLSServerName = %q, očakávam prázdne (fallback na Host)", cfg.SmtpTLSServerName)
		}
	})

	t.Run("prázdny allowlist je platný stav, nie chyba", func(t *testing.T) {
		baseEnv(t)
		t.Setenv(config.EnvSmtpAllowedDomains, "")
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("prázdny allowlist nesmie byť chyba (fail-closed je stav): %v", err)
		}
		if len(cfg.SmtpAllowedDomains) != 0 {
			t.Fatalf("SmtpAllowedDomains = %#v, očakávam prázdny zoznam", cfg.SmtpAllowedDomains)
		}
	})

	t.Run("prázdna položka CSV je chyba", func(t *testing.T) {
		baseEnv(t)
		t.Setenv(config.EnvSmtpAllowedDomains, "example.com,,example.org")
		if _, err := config.Load(); err == nil {
			t.Fatal("prázdna položka v allowliste musí zlyhať (tichá medzera = klam)")
		}
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
