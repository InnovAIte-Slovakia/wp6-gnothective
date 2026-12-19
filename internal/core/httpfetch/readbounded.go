// Package httpfetch holds shared HTTP response-body helpers used by the ingest,
// mcp, modelconfig and agentloop clients. It depends on the standard library
// only so that any layer can import it without creating an import cycle.
package httpfetch

import "io"

// ReadBounded reads at most limit bytes from body and returns the bytes read.
//
// The semantics are exactly those of io.ReadAll(io.LimitReader(body, limit)):
// the read stops once limit bytes have been consumed (a non-positive limit
// yields an empty result), partial data is returned together with any read
// error, and that error is propagated unchanged. ReadBounded never closes body;
// closing remains the caller's responsibility via defer.
func ReadBounded(body io.ReadCloser, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(body, limit))
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
