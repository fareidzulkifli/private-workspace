package wallet

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrValidation marks errors caused by invalid client input (HTTP 400).
var ErrValidation = errors.New("validation error")

// ErrConflict marks errors caused by the current state of the data, such as a
// closed month or a record that is still referenced elsewhere (HTTP 409).
var ErrConflict = errors.New("conflict")

// walletError carries a user-facing message and a classification sentinel.
type walletError struct {
	kind error
	msg  string
}

func (e *walletError) Error() string { return e.msg }

func (e *walletError) Unwrap() error { return e.kind }

func validationError(msg string) error {
	return &walletError{kind: ErrValidation, msg: msg}
}

func validationErrorf(format string, args ...any) error {
	return &walletError{kind: ErrValidation, msg: fmt.Sprintf(format, args...)}
}

func conflictError(msg string) error {
	return &walletError{kind: ErrConflict, msg: msg}
}

func errMonthClosed() error {
	return conflictError("wallet month is closed")
}

// isJSONInputError reports whether err came from decoding a client-supplied
// JSON value (for example a patch field of the wrong type).
func isJSONInputError(err error) bool {
	var typeErr *json.UnmarshalTypeError
	var syntaxErr *json.SyntaxError
	return errors.As(err, &typeErr) || errors.As(err, &syntaxErr)
}

func isForeignKeyConstraintError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

func isUniqueConstraintError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
