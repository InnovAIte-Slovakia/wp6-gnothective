package httpfetch_test

import (
	"errors"
	"io"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// errRead is the sentinel returned by the fault-injecting reader below.
var errRead = errors.New("injected read failure")

// payloadReader serves its payload on the first Read call. When failAfter is
// set every later Read returns err instead of io.EOF.
type payloadReader struct {
	data      []byte
	failAfter bool
	err       error
	served    bool
}

func (r *payloadReader) Read(p []byte) (int, error) {
	if r.served {
		if r.failAfter {
			return 0, r.err
		}
		return 0, io.EOF
	}
	r.served = true
	return copy(p, r.data), nil
}

// trackingCloser records whether ReadBounded closed the body. The contract is
// that it must not: Close stays with the caller.
type trackingCloser struct {
	io.Reader
	closed bool
}

func (c *trackingCloser) Close() error {
	c.closed = true
	return nil
}

// TestReadBounded covers the bounded-read contract: normal read, exact-limit
// boundary, truncation beyond the limit, empty body, zero limit and read-error
// propagation with partial data.
func TestReadBounded(t *testing.T) {
	tests := []struct {
		name      string
		payload   []byte
		limit     int64
		failAfter bool
		want      string
		wantErr   bool
	}{
		{name: "under limit", payload: []byte("hello"), limit: 16, want: "hello"},
		{name: "exact limit boundary", payload: []byte("12345"), limit: 5, want: "12345"},
		{name: "truncated beyond limit", payload: []byte("0123456789"), limit: 4, want: "0123"},
		{name: "empty body", limit: 8, want: ""},
		{name: "zero limit", payload: []byte("ignored"), limit: 0, want: ""},
		{name: "read error propagates with partial data", payload: []byte("partial"), limit: 32, failAfter: true, want: "partial", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &trackingCloser{Reader: &payloadReader{data: tt.payload, failAfter: tt.failAfter, err: errRead}}

			got, err := httpfetch.ReadBounded(body, tt.limit)

			if tt.wantErr {
				if !errors.Is(err, errRead) {
					t.Fatalf("error = %v, want %v", err, errRead)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("body = %q, want %q", got, tt.want)
			}
			if body.closed {
				t.Fatal("ReadBounded must not close the body")
			}
		})
	}
}

// TestReadBounded_ParityWithReadAllLimitReader pins the semantics to the
// reference expression io.ReadAll(io.LimitReader(body, limit)) across the same
// inputs, so any future reimplementation is checked against it byte-for-byte.
func TestReadBounded_ParityWithReadAllLimitReader(t *testing.T) {
	cases := []struct {
		name      string
		payload   []byte
		limit     int64
		failAfter bool
	}{
		{name: "under limit", payload: []byte("abc"), limit: 8},
		{name: "exact limit", payload: []byte("abc"), limit: 3},
		{name: "truncated", payload: []byte("abcdef"), limit: 2},
		{name: "empty", limit: 4},
		{name: "zero limit", payload: []byte("abc"), limit: 0},
		{name: "read error", payload: []byte("ab"), limit: 4, failAfter: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := io.ReadAll(io.LimitReader(&payloadReader{data: tc.payload, failAfter: tc.failAfter, err: errRead}, tc.limit))
			got, gotErr := httpfetch.ReadBounded(&trackingCloser{Reader: &payloadReader{data: tc.payload, failAfter: tc.failAfter, err: errRead}}, tc.limit)

			if !errors.Is(gotErr, wantErr) {
				t.Fatalf("error = %v, want %v", gotErr, wantErr)
			}
			if string(got) != string(want) {
				t.Fatalf("body = %q, want %q", got, want)
			}
		})
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
