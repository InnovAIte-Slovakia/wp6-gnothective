// Business metrický seam stavového stroja requirement (§2.8
// frozen spec requirement „reuse gnothective_investigations_total/failed_total").
//
// Účel: držať balík investigate import-free voči telemetry (vrstvenie
// §4.5) — manager/Trigger/claim/Q-203 volajú len tento seam, reálny transport
// (otel inštrumenty + gnothective_ prefix) montuje až cmd/gnothective adaptér
// (investigateMetrics, cmd/gnothective/investigate.go). Nil seam je platný:
// Manager i Q-203 fallbackujú na nopMetricsRecorder (rovnaký režim ako
// nopLogger, supervisor.go precedent).
package investigate

// Druhy investigácie pre MetricsRecorder.Investigation. Hodnoty sú viazané
// kontraktom §2.8 zlatých signálov (Traffic/Errors) a reused countermi:
//   - created  → gnothective_investigations_total   (Traffic, worker začal),
//   - failed   → gnothective_investigations_failed_total (Errors),
//   - terminal → úspešná terminácia (reported→closed); §2.8 nemá dedikovaný
//     counter (frozen spec: reuse iba dvoch vyššie), zatiaľ no-op
//     v cmd adaptéri — dokumentovaný gap (requirement dodá obsah).
const (
	KindCreated  = "created"
	KindFailed   = "failed"
	KindTerminal = "terminal"
)

// MetricsRecorder — business počítadlá + gauge stavového stroja. Malý povrch
// („declaring only what is used"): inc investície podľa druhu + nastavenie
// gauge zaseknutých neterminálnych investigácií (Q-203, norma „should be 0").
type MetricsRecorder interface {
	IncInvestigation(kind string)
	SetNonTerminalStalledGauge(count int)
}

// nopMetricsRecorder — default pre nil MetricsRecorder (no-op, cmd wiring
// dosadí reálny adaptér). Rovnaký režim ako nopLogger.
type nopMetricsRecorder struct{}

func (nopMetricsRecorder) IncInvestigation(string) {
	// intentionally empty: spĺňa MetricsRecorder pri nil metricsi — cmd wiring
	// dosadí reálny adaptér, dovtedy zámerný no-op (sonar S1186, #89).
}

func (nopMetricsRecorder) SetNonTerminalStalledGauge(int) {
	// intentionally empty: gauge tiež no-op bez adaptéra (sonar S1186, #89).
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
