package store

import (
	"database/sql/driver"
	"fmt"

	"modernc.org/sqlite"
)

func init() {
	// bitmap_or merges two chunk bitmaps as defined in docs/02 §9.1: a bitmap is
	// word_count*8 bytes. Overlapping ACK ranges OR together; the longer side is
	// preserved, so a short re-ACK cannot erase bits already recorded.
	sqlite.MustRegisterDeterministicScalarFunction("bitmap_or", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		a, ok := args[0].([]byte)
		if !ok {
			return nil, fmt.Errorf("bitmap must be blob")
		}
		b, ok := args[1].([]byte)
		if !ok {
			return nil, fmt.Errorf("bitmap must be blob")
		}
		n := len(a)
		if len(b) > n {
			n = len(b)
		}
		out := make([]byte, n)
		copy(out, a)
		for i, v := range b {
			out[i] |= v
		}
		return out, nil
	})
	// bitmap_word_count is the word count of the OR result, derived from the
	// two blobs so word_count stays consistent with bitmap when the incoming
	// range is longer than the stored one. It is a scalar function because
	// aggregate functions are illegal in an UPSERT SET clause.
	sqlite.MustRegisterDeterministicScalarFunction("bitmap_word_count", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		a, ok := args[0].([]byte)
		if !ok {
			return nil, fmt.Errorf("bitmap must be blob")
		}
		b, ok := args[1].([]byte)
		if !ok {
			return nil, fmt.Errorf("bitmap must be blob")
		}
		n := len(a)
		if len(b) > n {
			n = len(b)
		}
		return int64(n / 8), nil
	})
}

// TrustRepository is the persistence contract available before identity lands.
type TrustRepository interface {
	Trust(TrustedDevice) error
	Revoke([]byte) error
	IsTrusted([]byte) (bool, error)
	List() ([]TrustedDevice, error)
}

var _ TrustRepository = (*TrustRepo)(nil)
