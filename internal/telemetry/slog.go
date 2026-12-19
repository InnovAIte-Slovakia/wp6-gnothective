package telemetry

// Log delivery kontrakt (§2.8 "Log delivery" + "Požadované JSON polia
// každého logu"). Doručovací profil je daný prostredím:
//
//	in-cluster (dev|staging|prod) → štruktúrovaný JSON na stdout (Fluentd)
//	local-dev                     → Loki push profil (TELEMETRY_LOCAL_DEV.md)
//
// Miešanie profilov je zakázané a validované v Config.Validate. Tento balík
// dodáva ENCoder + identitu + korelačné polia; transport (stdout vs. Loki
// push writer) dostáva ako io.Writer — lokálny dev writer nie je implementovaný
// (TELEMETRY_LOCAL_DEV.md nie je v repozitári, research_facts U5), je to seam.
//
// Vlastné logy NEIDÚ cez OTLP log SDK (v repo balíku otel/log nie je a §2.8
// ich pre túto službu nepožaduje) — kanál je stdout/Loki.

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// Povinné JSON polia logu (§2.8). Mená sú presne tieto — Fluentd parser a
// LogQL `| json` dotazy na ne počítajú.
const (
	LogFieldTimestamp        = "timestamp"
	LogFieldLevel            = "level"
	LogFieldLogger           = "logger"
	LogFieldMessage          = "message"
	LogFieldProject          = "project"
	LogFieldServiceNamespace = "service_namespace"
	LogFieldServiceName      = "service_name"
	LogFieldDeploymentEnv    = "deployment_environment_name"
	LogFieldInstanceID       = "service_instance_id"
	LogFieldVersion          = "version"
	// Korelačné polia — len keď je span aktívny (§2.8 Korelácia: korelácia
	// je primárne cez JSON body polia, nie cez Loki metadata).
	LogFieldTraceID = "traceId"
	LogFieldSpanID  = "spanId"
	// Chybové polia — len pri chybe (§2.8).
	LogFieldError = "error"
	LogFieldStack = "stack"
)

// LoggerProvider — továreň na *slog.Logger s identitou a koreláciou.
// Jedna inštancia na celú aplikáciu (identita je konštantná); Logger(name) voliteľne
// rozlišuje komponentu (logger = "ingest", "api", ...).
type LoggerProvider struct {
	cfg Config
	w   io.Writer
}

// NewLoggerProvider — provider píšúci do w; w == nil ⇒ os.Stdout
// (in-cluster profil). Pre testy a local-dev seam sa dodáva vlastný writer.
func NewLoggerProvider(cfg Config, w io.Writer) *LoggerProvider {
	return &LoggerProvider{cfg: cfg, w: nonNilWriter(w)}
}

// nonNilWriter — w == nil ⇒ os.Stdout. Bez guardu by slog.NewJSONHandler
// dostal nil writer a PRVÝ log by spadol na nil dereference — a to je presne
// cesta Initu (NewLoggerProvider(cfg, nil)), teda štart celej služby.
// os.Stdout sa číta pri VOLANÍ (nie v init), aby ho testy vedeli presmerovať.
func nonNilWriter(w io.Writer) io.Writer {
	if w == nil {
		return os.Stdout
	}
	return w
}

// Logger — logger s identitou služby + menom komponenty. Vracia *slog.Logger,
// žiadne vlastné wrapper rozhranie.
//
// DÔLEŽITÉ: korelácia funguje len cez *Context varianty (InfoContext, ...),
// lebo trace kontext sa berie z contextu. Obyčajné Info() má prázdny ctx
// ⇒ traceId/spanId sa neobjavia (nie je to chyba, je to absencia spánu).
func (p *LoggerProvider) Logger(name string) *slog.Logger {
	h := NewTraceContextHandler(p.w, &slog.HandlerOptions{
		ReplaceAttr: replaceRequiredFields,
	})
	return slog.New(h).With(p.cfg.LogIdentityAttrs(name)...)
}

// LogIdentityAttrs — povinné identity polia logu v snake_case tvare (§2.8).
// Nie sú to resource kľúče (tie sú bodkované) — Fluentd parsuje JSON body,
// preto pole `service_name`, nie `service.name`.
func (c Config) LogIdentityAttrs(loggerName string) []any {
	out := []any{
		slog.String(LogFieldLogger, loggerName),
		slog.String(LogFieldProject, c.Project),
		slog.String(LogFieldServiceNamespace, c.ServiceNamespace),
		slog.String(LogFieldServiceName, c.ServiceName),
		slog.String(LogFieldDeploymentEnv, c.DeployEnv),
		slog.String(LogFieldInstanceID, c.InstanceID),
		slog.String(LogFieldVersion, c.ServiceVersion),
	}
	return out
}

// replaceRequiredFields — premenuje slog defaults na mená vyžadované
// štandardom: time → timestamp, msg → message. `level` ostáva. Nič iné sa
// neprekladá (identity polia pridávame sami, s správnymi menami).
func replaceRequiredFields(_ []string, a slog.Attr) slog.Attr {
	switch a.Key {
	case slog.TimeKey:
		a.Key = LogFieldTimestamp
	case slog.MessageKey:
		a.Key = LogFieldMessage
	}
	return a
}

// traceContextHandler — obal nad JSON handlerom, ktorý do záznamu pridá
// traceId/spanId, ak je v kontexte aktívny (validný) span.
type traceContextHandler struct{ h slog.Handler }

// NewTraceContextHandler — JSON handler na w + korelačné vkladanie.
// w == nil ⇒ os.Stdout (rovnaký default ako NewLoggerProvider).
func NewTraceContextHandler(w io.Writer, opts *slog.HandlerOptions) slog.Handler {
	if opts == nil {
		opts = new(slog.HandlerOptions)
	}
	if opts.ReplaceAttr == nil {
		opts.ReplaceAttr = replaceRequiredFields
	} else {
		inner := opts.ReplaceAttr
		opts.ReplaceAttr = func(groups []string, a slog.Attr) slog.Attr {
			return replaceRequiredFields(groups, inner(groups, a))
		}
	}
	return traceContextHandler{h: slog.NewJSONHandler(nonNilWriter(w), opts)}
}

func (t traceContextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return t.h.Enabled(ctx, level)
}

func (t traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone() // nemutujeme záznam volajúceho
		r.AddAttrs(
			slog.String(LogFieldTraceID, sc.TraceID().String()),
			slog.String(LogFieldSpanID, sc.SpanID().String()),
		)
	}
	return t.h.Handle(ctx, r)
}

func (t traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceContextHandler{h: t.h.WithAttrs(attrs)}
}

func (t traceContextHandler) WithGroup(name string) slog.Handler {
	return traceContextHandler{h: t.h.WithGroup(name)}
}

// LogError — chybový log s povinnými error/stack poliami (§2.8: "error +
// stack len pri chybe"). Stack sa inde nevytvára — info logy sú lacné.
func LogError(ctx context.Context, l *slog.Logger, msg string, err error, args ...any) {
	if l == nil {
		return
	}
	if err != nil {
		args = append(args, LogFieldError, err.Error(), LogFieldStack, string(debug.Stack()))
	}
	l.ErrorContext(ctx, msg, args...)
}

// TrimMessage — ochrana proti unikaniu dlhých payloadov do logu (bounded
// message; §2.8 zakazuje volné texty v Loki labeloch, tu ide o body, ale
// rovnaká disciplína platí pre size).
func TrimMessage(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
