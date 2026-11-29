package ksm

import (
	"errors"
	"fmt"
)

// Lookup failures that retrying cannot fix: the vault answered, but the reference does not
// resolve to exactly one record. Test with errors.Is; the error text stays the specific message.
var (
	// ErrRecordNotFound means no record matches the title, UID, folder path or notation.
	ErrRecordNotFound = errors.New("record not found")
	// ErrAmbiguousRecord means several records match and strict lookup is enabled.
	ErrAmbiguousRecord = errors.New("several records match")
)

type lookupError struct {
	kind error
	msg  string
}

func (e *lookupError) Error() string { return e.msg }
func (e *lookupError) Unwrap() error { return e.kind }

func notFoundf(format string, args ...any) error {
	return &lookupError{kind: ErrRecordNotFound, msg: fmt.Sprintf(format, args...)}
}

func ambiguousf(format string, args ...any) error {
	return &lookupError{kind: ErrAmbiguousRecord, msg: fmt.Sprintf(format, args...)}
}

// IsLookupError reports whether err means the reference does not resolve to exactly one
// record, as opposed to Keeper being unreachable.
func IsLookupError(err error) bool {
	return errors.Is(err, ErrRecordNotFound) || errors.Is(err, ErrAmbiguousRecord)
}
